package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deployarchive"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/state"
)

// The custody of sealing keys (#1024): the ledger names each
// key-encryption key by id and fingerprint, and the key itself is a file under the
// identity directory. Every function here that writes a file runs under the identity
// directory's exclusion, which its caller holds, writes the file durably BEFORE the
// ledger names it, and answers the files it wrote, a failure's included, for the
// caller to hand back to the service account.

// ErrSealingKeysNotHere is a deployment whose identity lives in a store: its keys
// are kept as files under the file identity backend only so far, as a workspaces
// App's key is (#991).
var ErrSealingKeysNotHere = errors.New("sealing keys are kept as files under the file identity " +
	"backend only so far (" + config.WorkspacesAppKeyFollowUp + "), and this deployment keeps its identity in a store")

// ErrSealingKeyNotHeld is the ledger's current key not held here, or not as the
// ledger recorded it: nothing is minted or rotated over it, and it is imported.
var ErrSealingKeyNotHeld = errors.New("the ledger's current sealing key is not held on this host")

// SealingKeysHere refuses a deployment whose identity is not kept as files.
func SealingKeysHere(cfg *config.Config) error {
	if cfg.Server == nil {
		return errors.New("sealing keys are the control plane's, and this config has no server section")
	}

	if cfg.Server.IdentityBackendKind() != config.IdentityFile {
		return ErrSealingKeysNotHere
	}

	return nil
}

// SealingRing is the ring of this deployment's keys, read from its identity
// directory and each held to the fingerprint the ledger recorded for it.
//
// UNDER THE STORE IDENTITY BACKEND IT HOLDS NO KEY FILE: every key file it is asked
// for is refused with ErrSealingKeysNotHere, so one left behind by a deployment that
// moved its identity into a store is never sealed under. A key the ledger records in
// AWS KMS is the KMS service's, under either backend.
func SealingRing(ctx context.Context, cfg *config.Config, deployment string, a *alloc.Allocator) sealing.Ring {
	return fileRing(ctx, cfg, deployment, a).WithService(kmsKeyService(), func(id string) (string, bool, error) {
		if a == nil {
			// NO LEDGER TO ASK: every key is a file, held to what the ring is told.
			return "", false, nil
		}

		keys, err := a.SealingKeys(ctx)
		if err != nil {
			return "", false, err
		}

		for i := range keys {
			if keys[i].ID != id {
				continue
			}

			switch keys[i].Provider {
			case alloc.SealingLocal:
				return "", false, nil
			case alloc.SealingAWSKMS:
				return keys[i].Ref, true, nil
			default:
				return "", false, unknownProvider(keys[i])
			}
		}

		return "", false, fmt.Errorf("the ledger names no key %s", id)
	})
}

// fileRing is the ring of the deployment's key files: refused, every one, under the
// store identity backend, whose keys are a key-management service's.
func fileRing(ctx context.Context, cfg *config.Config, deployment string, a *alloc.Allocator) sealing.Ring {
	if err := SealingKeysHere(cfg); err != nil {
		identityDir := ""
		if cfg.Server != nil {
			identityDir = cfg.Server.IdentityDir
		}

		return sealing.NewRefusedRing(identityDir, deployment, err)
	}

	return sealing.NewRing(cfg.Server.IdentityDir, deployment, func(id string) (string, error) {
		fingerprints, err := LedgerFingerprints(ctx, a)
		if err != nil {
			return "", err
		}

		fp, ok := fingerprints[id]
		if !ok {
			return "", fmt.Errorf("the ledger names no key %s", id)
		}

		return fp, nil
	})
}

// LedgerFingerprints is the fingerprint the ledger recorded for every key it names.
//
// READ APART FROM ANY TRANSACTION THE RING SERVES: a ring asked inside a write reads
// the ledger through its reader pool, which is sound because a fingerprint, once
// recorded, is never changed by any query billet has.
func LedgerFingerprints(ctx context.Context, a *alloc.Allocator) (map[string]string, error) {
	keys, err := a.SealingKeys(ctx)
	if err != nil {
		return nil, err
	}

	out := make(map[string]string, len(keys))
	for i := range keys {
		out[keys[i].ID] = keys[i].Fingerprint
	}

	return out, nil
}

// LedgerKeys is what the ledger recorded of every key it names, for an import: its
// fingerprint, and whether it is retired.
func LedgerKeys(ctx context.Context, a *alloc.Allocator) (map[string]sealing.LedgerKey, error) {
	keys, err := a.SealingKeys(ctx)
	if err != nil {
		return nil, err
	}

	return LedgerKeysOf(keys), nil
}

// LedgerKeysOf is LedgerKeys over a registry already read.
func LedgerKeysOf(keys []alloc.SealingKey) map[string]sealing.LedgerKey {
	out := make(map[string]sealing.LedgerKey, len(keys))
	for i := range keys {
		k := &keys[i]
		out[k.ID] = sealing.LedgerKey{Fingerprint: k.Fingerprint, Retired: k.State == alloc.SealingKeyRetired}
	}

	return out
}

// PeekArchivedSealingKeys reads the key registry of the SQLite ledger a deployment
// archive at dir carries, found false when the archive carries none (a PostgreSQL
// ledger travels as a dump, which is read by no one but pg_restore).
//
// It answers too the ids the archived ledger's data keys name and its registry does
// not register.
func PeekArchivedSealingKeys(ctx context.Context, dir string) ([]alloc.SealingKey, []string, bool, error) {
	path := filepath.Join(dir, filepath.FromSlash(deployarchive.EntryLedger))

	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil, false, nil
	}

	records, dangling, err := state.PeekSealingKeys(ctx, path)
	if err != nil {
		return nil, nil, false, err
	}

	return keysOf(records), dangling, true, nil
}

// WaitedOn reports whether values wait on k: it is current or previous, or a data key
// is still wrapped under it, whatever its state says, or its use was not read. A
// retired key read to wrap nothing is the only one a backup or a report may pass over.
func WaitedOn(k alloc.SealingKey) bool {
	return k.State != alloc.SealingKeyRetired || !k.UseKnown || k.Wraps > 0
}

// KeysOfRecords is a registry read outside the allocator (a peek, a dump's snapshot)
// as the allocator's keys, each with its use.
func KeysOfRecords(records []state.SealingKeyRecord) []alloc.SealingKey { return keysOf(records) }

func keysOf(records []state.SealingKeyRecord) []alloc.SealingKey {
	keys := make([]alloc.SealingKey, 0, len(records))
	for _, r := range records {
		keys = append(keys, alloc.SealingKey{ID: r.ID, Provider: alloc.SealingProvider(r.Provider), Ref: r.Ref,
			Fingerprint: r.Fingerprint, State: alloc.SealingKeyState(r.State), Wraps: r.Wraps, UseKnown: true})
	}

	return keys
}

// PeekSealingKeys reads the ledger's registry of keys without opening the ledger as
// anything that creates, locks, claims, migrates or writes, for a restore that has just
// put a ledger back and must not change it before its first start. behind is a ledger
// of an older schema, which the control plane migrates at that start and whose
// registry is not read here. dangling is the ids its data keys name and its registry
// does not register.
func PeekSealingKeys(ctx context.Context, cfg *config.Config) ([]alloc.SealingKey, []string, bool, error) {
	var (
		applied  []state.AppliedMigration
		records  []state.SealingKeyRecord
		dangling []string
	)

	if cfg.Server.LedgerBackend() == config.StatePostgres {
		dsn, err := LedgerDSN(cfg)
		if err != nil {
			return nil, nil, false, err
		}

		peeked, err := state.PeekPostgresLedger(ctx, dsn)
		if err != nil {
			return nil, nil, false, err
		}

		if applied = peeked.Migrations; !atSchema(applied) {
			return nil, nil, true, nil
		}

		if records, dangling, err = state.PeekPostgresSealingKeys(ctx, dsn); err != nil {
			return nil, nil, false, err
		}
	} else {
		path := state.LedgerPath(cfg.Server.IdentityDir)

		peeked, err := state.PeekMigrations(ctx, path)
		if err != nil {
			return nil, nil, false, err
		}

		if applied = peeked; !atSchema(applied) {
			return nil, nil, true, nil
		}

		if records, dangling, err = state.PeekSealingKeys(ctx, path); err != nil {
			return nil, nil, false, err
		}
	}

	return keysOf(records), dangling, false, nil
}

// atSchema reports whether applied reaches this billet's schema.
func atSchema(applied []state.AppliedMigration) bool {
	newest := 0
	for _, m := range applied {
		newest = max(newest, m.Version)
	}

	return newest >= state.LatestSchemaVersion()
}

// heldAsRecorded reads a key the ledger names and holds it to the ledger's
// fingerprint.
func heldAsRecorded(identityDir, deployment string, k alloc.SealingKey) error {
	key, err := sealing.Read(sealing.Dir(identityDir), deployment, k.ID)
	if err != nil {
		return err
	}

	if sealing.Fingerprint(deployment, k.ID, key) != k.Fingerprint {
		return fmt.Errorf("%w: key %s", sealing.ErrKeyMismatch, k.ID)
	}

	return nil
}

// keyHeld proves this host can use a key the ledger names: a file held to the
// ledger's fingerprint, or a key in KMS that answers a probe. files is why key files
// are refused here (SealingKeysHere), nil where they are kept: a refused key file is
// never read, so one left behind never answers for the deployment.
func keyHeld(ctx context.Context, identityDir, deployment string, k alloc.SealingKey, files error) error {
	switch k.Provider {
	case alloc.SealingAWSKMS:
		return probeKMSKey(ctx, kmsKeyService(), k.Ref, deployment, k.ID)
	case alloc.SealingLocal:
		if files != nil {
			return fmt.Errorf("key %s is a key file: %w", k.ID, files)
		}

		return heldAsRecorded(identityDir, deployment, k)
	default:
		return unknownProvider(k)
	}
}

// notHeld says a key the ledger names is not usable here: ErrSealingKeyNotHeld when
// that is proved (no file, another key's file, a key KMS refuses), and only could not
// tell when it is not (KMS denied, throttled or did not answer the probe).
func notHeld(k alloc.SealingKey, err error) error {
	if ProvedUnusable(err) {
		return fmt.Errorf("%w: key %s: %w", ErrSealingKeyNotHeld, k.ID, err)
	}

	return fmt.Errorf("could not tell whether key %s is usable here: %w", k.ID, err)
}

// ProvedUnusable reports whether what a key's check answered proves this host cannot
// use it (no file, another key's file or another deployment's, a key KMS refuses or
// that opens another data key, a key file where none are kept, a provider billet does
// not know), rather than only failing to tell (a read that failed, KMS denied,
// throttled or unanswered). The one classification every report and verdict shares.
func ProvedUnusable(err error) bool {
	return errors.Is(err, sealing.ErrKeyAbsent) || errors.Is(err, sealing.ErrKeyMismatch) ||
		errors.Is(err, sealing.ErrNotThisDeployment) || errors.Is(err, sealing.ErrKeyUnusable) ||
		errors.Is(err, sealing.ErrWrongKey) || errors.Is(err, ErrSealingKeysNotHere) ||
		errors.Is(err, ErrUnknownProvider)
}

// ErrUnknownProvider is a key the ledger says is held somewhere billet does not hold
// keys: never read as a file, never left out of anything that counts keys.
var ErrUnknownProvider = errors.New("the ledger names a sealing key held where billet holds none")

func unknownProvider(k alloc.SealingKey) error {
	return fmt.Errorf("%w: key %s, provider %q", ErrUnknownProvider, k.ID, k.Provider)
}

func currentKey(ctx context.Context, a *alloc.Allocator) (alloc.SealingKey, error) {
	keys, err := a.SealingKeys(ctx)
	if err != nil {
		return alloc.SealingKey{}, err
	}

	for i := range keys {
		if keys[i].State == alloc.SealingKeyCurrent {
			return keys[i], nil
		}
	}

	// KEYS AND NONE CURRENT is a registry billet never writes, and no first key is made
	// past it: said before any key file is written, not after.
	if len(keys) > 0 {
		return alloc.SealingKey{}, fmt.Errorf("%w: the ledger names %d sealing keys and none is current",
			alloc.ErrSealingKeyRefused, len(keys))
	}

	return alloc.SealingKey{}, alloc.ErrNoSealingKey
}

// MintSealingKey makes the ledger's first key-encryption key when it has none, and
// answers the current key's id, whether this call made it, and the key files it
// touched: written, or the current key's proved held here, whose ownership a
// privileged caller repairs too (a run that died between naming a key and handing it
// back left it root's). A current key this host does not hold as the ledger recorded
// it is ErrSealingKeyNotHeld, never answered by minting. A registration that loses a
// race to another leaves its file, unnamed and never removed, and answers the winner
// only once the winner is proved held here too.
func MintSealingKey(ctx context.Context, a *alloc.Allocator, identityDir, deployment, by string) (string, bool,
	[]string, error,
) {
	current, err := currentKey(ctx, a)

	switch {
	case err == nil:
		if herr := keyHeld(ctx, identityDir, deployment, current, nil); herr != nil {
			return current.ID, false, nil, notHeld(current, herr)
		}

		return current.ID, false, filesOf(current), nil
	case !errors.Is(err, alloc.ErrNoSealingKey):
		return "", false, nil, err
	}

	id, fp, err := installNewKey(identityDir, deployment)
	if err != nil {
		return "", false, touchedOnFailure(id), err
	}

	wrote := []string{id}

	if err := a.RegisterSealingKey(ctx, id, fp, by); err != nil {
		if winner, cerr := currentKey(ctx, a); errors.Is(err, alloc.ErrSealingKeyRefused) && cerr == nil {
			if herr := keyHeld(ctx, identityDir, deployment, winner, nil); herr != nil {
				return winner.ID, false, wrote, fmt.Errorf("made by another run: %w", notHeld(winner, herr))
			}

			return winner.ID, false, append(wrote, filesOf(winner)...), nil
		}

		return "", false, wrote, fmt.Errorf("key %s is written to %s and not named by the ledger: %w", id,
			sealing.Dir(identityDir), err)
	}

	return id, true, wrote, nil
}

// touchedOnFailure is the key a failed install published anyway, for its hand-back.
// filesOf is k's file for a hand-back: a key file's id, and nothing for a key no file
// holds.
func filesOf(k alloc.SealingKey) []string {
	if k.Provider != alloc.SealingLocal {
		return nil
	}

	return []string{k.ID}
}

func touchedOnFailure(id string) []string {
	if id == "" {
		return nil
	}

	return []string{id}
}

// RotateSealingKey makes a new key-encryption key current, re-wrapping every data key
// under it, and answers its id, how many data keys moved and the key files it wrote.
// The current key must be held here as the ledger recorded it first: a rotation is
// no way past a key that is lost. The new file is durable before the ledger names
// it; a rotation the ledger refuses leaves it unnamed.
func RotateSealingKey(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, identityDir, by string) (
	string, int, []string, error,
) {
	current, err := currentKey(ctx, a)
	if err != nil {
		return "", 0, nil, err
	}

	if err := keyHeld(ctx, identityDir, ring.Deployment(), current, nil); err != nil {
		return "", 0, nil, notHeld(current, err)
	}

	id, fp, err := installNewKey(identityDir, ring.Deployment())
	if err != nil {
		return "", 0, touchedOnFailure(id), err
	}

	ring.Expect(id, fp)

	n, err := rewrapAndCommit(ctx, a, ring, id, func(read []alloc.DataKey, rewrapped map[string]string) (int, error) {
		return a.RotateSealingKey(ctx, current.ID, id, fp, by, read, rewrapped)
	})
	if err != nil {
		return id, 0, []string{id}, fmt.Errorf("key %s is written to %s and not named by the ledger: %w", id,
			sealing.Dir(identityDir), err)
	}

	return id, n, []string{id}, nil
}

// RotateToKMSSealingKey makes a key held in AWS KMS under keyARN current, re-wrapping
// every data key under it, and answers its id and how many data keys moved. The
// current key must be held here as the ledger recorded it, and the new one must answer
// a probe from this host, before the ledger names it.
//
// files is why key files are refused here (SealingKeysHere), nil where they are kept:
// a rotation away from a key file is refused under it before anything is read.
func RotateToKMSSealingKey(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, identityDir, keyARN,
	by string, files error,
) (string, int, error) {
	current, err := currentKey(ctx, a)
	if err != nil {
		return "", 0, err
	}

	if err := keyHeld(ctx, identityDir, ring.Deployment(), current, files); err != nil {
		return "", 0, notHeld(current, err)
	}

	id, err := sealing.NewID()
	if err != nil {
		return "", 0, err
	}

	if err := probeKMSKey(ctx, kmsKeyService(), keyARN, ring.Deployment(), id); err != nil {
		return "", 0, err
	}

	ring.ExpectRemote(id, keyARN)

	n, err := rewrapAndCommit(ctx, a, ring, id, func(read []alloc.DataKey, rewrapped map[string]string) (int, error) {
		return a.RotateToKMSSealingKey(ctx, current.ID, id, keyARN, by, read, rewrapped)
	})

	return id, n, err
}

// rewrapAndCommit re-wraps every data key under toID through ring, outside any ledger
// transaction, then commits the set, which the ledger records only if it still holds
// exactly what was read.
func rewrapAndCommit(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, toID string,
	commit func([]alloc.DataKey, map[string]string) (int, error),
) (int, error) {
	read, err := a.SealingDataKeys(ctx)
	if err != nil {
		return 0, err
	}

	rewrapped := make(map[string]string, len(read))

	for i := range read {
		dk := &read[i]

		to, err := ring.RewrapDataKey(ctx, dataKeyPlace(*dk), dk.Wrapped, toID)
		if err != nil {
			return 0, fmt.Errorf("re-wrap data key %s from key %s: %w", dk.ID, dk.KeyID, err)
		}

		rewrapped[dk.ID] = to
	}

	return commit(read, rewrapped)
}

// MintKMSSealingKey makes a key held in AWS KMS under keyARN the ledger's first, once
// it answers a probe from this host, and answers the current key's id and whether this
// call made it. A ledger that already has a current key answers it, proved held here,
// as MintSealingKey does.
func MintKMSSealingKey(ctx context.Context, a *alloc.Allocator, identityDir, deployment, keyARN, by string,
	files error,
) (string, bool, error) {
	current, err := currentKey(ctx, a)

	switch {
	case err == nil:
		if herr := keyHeld(ctx, identityDir, deployment, current, files); herr != nil {
			return current.ID, false, notHeld(current, herr)
		}

		return current.ID, false, nil
	case !errors.Is(err, alloc.ErrNoSealingKey):
		return "", false, err
	}

	id, err := sealing.NewID()
	if err != nil {
		return "", false, err
	}

	if err := probeKMSKey(ctx, kmsKeyService(), keyARN, deployment, id); err != nil {
		return "", false, err
	}

	if err := a.RegisterKMSSealingKey(ctx, id, keyARN, by); err != nil {
		// A RACE LOST TO ANOTHER FIRST KEY answers the winner, once it is proved usable
		// here as any current key is.
		if winner, cerr := currentKey(ctx, a); errors.Is(err, alloc.ErrSealingKeyRefused) && cerr == nil {
			if herr := keyHeld(ctx, identityDir, deployment, winner, files); herr != nil {
				return winner.ID, false, fmt.Errorf("made by another run: %w", notHeld(winner, herr))
			}

			return winner.ID, false, nil
		}

		return "", false, err
	}

	return id, true, nil
}

// prepareAttempts bounds how often DataKeyFor prepares a data key again after a
// rotation replaced the key it wrapped it under.
const prepareAttempts = 3

// DataKeyFor is the owner's data key within its domain, made and wrapped under the
// current key when it has none: the one way a feature that seals gets its owner's data
// key.
//
// THE WRAPPING HAPPENS BEFORE THE LEDGER'S TRANSACTION BEGINS, so no write holds the
// single writer slot while a key is used; the transaction records it only if the key it
// was wrapped under is still current, and answers another writer's data key when that
// one won. A rotation in between is prepared for again, a few times.
func DataKeyFor(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, domain sealing.Domain, owner string) (
	alloc.DataKey, error,
) {
	if err := sealing.CheckPlace(domain, owner); err != nil {
		return alloc.DataKey{}, err
	}

	// A BROWSER CONTEXT'S DATA KEY IS MADE ONLY WHILE ITS CONTEXT STANDS (#1023), by the
	// context's own path, so a deleted context never has one again.
	if domain == sealing.DomainBrowserContexts {
		return alloc.DataKey{}, errors.New("a browser context's data key is made with its context, " +
			"never here")
	}

	// AN APPLICATION'S WEBHOOK'S DATA KEY IS MADE ONLY WHILE ITS APPLICATION STANDS (#1028),
	// by the webhook's own path (webhookDataKey), so a removed application never has one
	// again.
	if domain == sealing.DomainApplicationWebhooks {
		return alloc.DataKey{}, errors.New("an application's webhook data key is made with its webhook, never here")
	}

	for range prepareAttempts {
		dk, err := a.ExistingDataKey(ctx, string(domain), owner)
		if err == nil || !errors.Is(err, alloc.ErrNoDataKey) {
			return dk, err
		}

		keyID, err := a.CurrentSealingKey(ctx)
		if err != nil {
			return alloc.DataKey{}, err
		}

		id, err := sealing.NewID()
		if err != nil {
			return alloc.DataKey{}, err
		}

		p := alloc.DataKey{ID: id, Domain: string(domain), Owner: owner, KeyID: keyID}

		if p.Wrapped, err = ring.WrapNewDataKey(ctx, dataKeyPlace(p)); err != nil {
			return alloc.DataKey{}, fmt.Errorf("make %s %s's data key: %w", domain, owner, err)
		}

		dk, err = a.RecordDataKey(ctx, p)
		if !errors.Is(err, alloc.ErrSealingKeyMoved) {
			return dk, err
		}
	}

	return alloc.DataKey{}, fmt.Errorf("%s %s's data key: the current key changed under %d attempts: %w", domain,
		owner, prepareAttempts, alloc.ErrSealingKeyMoved)
}

// dataKeyPlace is where a data key belongs, as the ring binds it.
func dataKeyPlace(dk alloc.DataKey) sealing.DataKeyPlace {
	return sealing.DataKeyPlace{Domain: sealing.Domain(dk.Domain), Owner: dk.Owner, DataKeyID: dk.ID, KeyID: dk.KeyID}
}

// RetireSealingKey retires a key the ledger proves wraps nothing, then moves its file
// aside, never deleting it. A key whose file is not here at all is retired in the
// ledger and answered moved false: it wraps nothing, so nothing waits on it.
func RetireSealingKey(ctx context.Context, a *alloc.Allocator, identityDir, deployment, id, by string) (bool, error) {
	if err := a.RetireSealingKey(ctx, id, by); err != nil {
		return false, err
	}

	// A KEY IN KMS HAS NO FILE HERE: the ledger's proof is the whole retirement, and
	// disabling the key, or scheduling its deletion, is the operator's, in AWS.
	keys, err := a.SealingKeys(ctx)
	if err != nil {
		return false, err
	}

	i := slices.IndexFunc(keys, func(k alloc.SealingKey) bool { return k.ID == id })
	if i < 0 {
		return false, fmt.Errorf("the ledger no longer names key %s", id)
	}

	switch keys[i].Provider {
	case alloc.SealingAWSKMS:
		return false, nil
	case alloc.SealingLocal:
	default:
		return false, unknownProvider(keys[i])
	}

	fingerprints, err := LedgerFingerprints(ctx, a)
	if err != nil {
		return false, err
	}

	err = sealing.Retire(durablefile.Installer{}, sealing.Dir(identityDir), deployment, id, fingerprints[id])
	if errors.Is(err, sealing.ErrKeyAbsent) {
		return false, nil
	}

	return err == nil, err
}

// installNewKey writes a new key's file and answers its id and fingerprint. A failure
// answers the id still when the file was published before it failed, so the caller
// hands it back.
func installNewKey(identityDir, deployment string) (string, string, error) {
	id, err := sealing.NewID()
	if err != nil {
		return "", "", err
	}

	k, err := sealing.NewKey()
	if err != nil {
		return "", "", err
	}

	dir := sealing.Dir(identityDir)

	if err := sealing.Install(durablefile.Installer{}, dir, deployment, id, k); err != nil {
		if body, eerr := sealing.Encode(deployment, id, k); eerr == nil && sealing.Published(dir, id, body) {
			return id, "", err
		}

		return "", "", err
	}

	return id, sealing.Fingerprint(deployment, id, k), nil
}

// SealingKeyFile is one registered key and what this host holds of it.
type SealingKeyFile struct {
	Key alloc.SealingKey
	// Held is nil when this host's file opens as the key the ledger recorded;
	// otherwise why not: sealing.ErrKeyAbsent for a key no file holds,
	// sealing.ErrKeyMismatch for a file holding another key, anything else a file
	// that could not be read. For a key held in KMS it is the answer to a probe, once
	// ProbeRemoteSealingKeys has asked, and nil until then: no file is expected here.
	Held error
	// Remote is a key held in a key-management service, not in a file.
	Remote bool
	// Probed is a remote key ProbeRemoteSealingKeys asked: until then its Held says
	// nothing, and no report calls it usable.
	Probed bool
}

// SealingKeysReport compares the ledger's registry with this host's key files.
type SealingKeysReport struct {
	Keys []SealingKeyFile
	// Unnamed are key files the ledger names in no row: a mint that lost its race,
	// or a key imported for another ledger.
	Unnamed []string
	// Dangling are ids the ledger's data keys name and its registry does not
	// register: nothing sealed under them opens anywhere.
	Dangling []string
}

// Missing is the registered keys this host cannot open as recorded. A retired key
// is listed too: it wraps nothing, so it is reported, and nothing waits on it.
func (r SealingKeysReport) Missing() []SealingKeyFile {
	var out []SealingKeyFile

	for i := range r.Keys {
		if r.Keys[i].Held != nil {
			out = append(out, r.Keys[i])
		}
	}

	return out
}

// Blocking is the missing keys that are current or still wrap a data key, whatever
// their state says: the ones values wait on.
func (r SealingKeysReport) Blocking() []SealingKeyFile {
	var out []SealingKeyFile

	missing := r.Missing()
	for i := range missing {
		// NARROWER THAN WaitedOn, which a backup applies to what it may not leave out: a
		// missing previous key read to wrap nothing blocks no value. One whose use was
		// not read blocks.
		if k := missing[i].Key; k.State == alloc.SealingKeyCurrent || !k.UseKnown || k.Wraps > 0 {
			out = append(out, missing[i])
		}
	}

	return out
}

// ReadSealingKeys reports, for every key the ledger names, whether this host holds it
// as the ledger recorded it, and every key file the ledger does not name. It reads as
// an observer: no lock, nothing created. files is why key files are refused here
// (SealingKeysHere), nil where they are kept: a refused key file is reported refused
// and never read, and no key directory is listed.
func ReadSealingKeys(ctx context.Context, a *alloc.Allocator, identityDir, deployment string, files error) (
	SealingKeysReport, error,
) {
	keys, dangling, err := a.SealingKeysInUse(ctx)
	if err != nil {
		return SealingKeysReport{}, err
	}

	report, err := CompareSealingKeys(keys, identityDir, deployment, files)
	report.Dangling = dangling

	return report, err
}

// CompareSealingKeys is ReadSealingKeys over a registry already read.
func CompareSealingKeys(keys []alloc.SealingKey, identityDir, deployment string, files error) (SealingKeysReport,
	error,
) {
	var out SealingKeysReport

	named := map[string]bool{}

	for i := range keys {
		named[keys[i].ID] = true

		switch keys[i].Provider {
		case alloc.SealingAWSKMS:
			out.Keys = append(out.Keys, SealingKeyFile{Key: keys[i], Remote: true})
		case alloc.SealingLocal:
			held := files
			if held == nil {
				held = heldAsRecorded(identityDir, deployment, keys[i])
			}

			out.Keys = append(out.Keys, SealingKeyFile{Key: keys[i], Held: held})
		default:
			out.Keys = append(out.Keys, SealingKeyFile{Key: keys[i], Held: unknownProvider(keys[i])})
		}
	}

	// NO KEY DIRECTORY IS LISTED WHERE KEY FILES ARE REFUSED.
	if files == nil {
		current, retired, err := sealing.Present(sealing.Dir(identityDir))
		if err != nil {
			return out, err
		}

		for _, ids := range [][]string{current, retired} {
			for _, id := range ids {
				if !named[id] {
					out.Unnamed = append(out.Unnamed, id)
				}
			}
		}
	}

	return out, nil
}

// ProbeRemoteSealingKeys asks KMS whether this host can use each key the report says
// is held there that values wait on (WaitedOn), and records its answer: what `key
// status` and `billet check` say of a key no file holds. A key retired that wraps
// nothing is left unasked (Probed false): no value waits on it, its retirement told the
// operator it may be destroyed, and `billet init iam --control-plane-sealing` grants
// nothing on it, so asking it would only report a key nobody needs as could-not-tell.
func ProbeRemoteSealingKeys(ctx context.Context, deployment string, r *SealingKeysReport) {
	service := kmsKeyService()

	for i := range r.Keys {
		if k := &r.Keys[i]; k.Remote && WaitedOn(k.Key) {
			k.Held, k.Probed = probeKMSKey(ctx, service, k.Key.Ref, deployment, k.Key.ID), true
		}
	}
}

// LocalSealingKeys is the keys a registry names that are files, the only ones a key
// archive carries or a host installs; a key held where billet holds none refuses, never
// left out.
func LocalSealingKeys(keys []alloc.SealingKey) ([]alloc.SealingKey, error) {
	var out []alloc.SealingKey

	for i := range keys {
		switch keys[i].Provider {
		case alloc.SealingLocal:
			out = append(out, keys[i])
		case alloc.SealingAWSKMS:
		default:
			return nil, unknownProvider(keys[i])
		}
	}

	return out, nil
}

// ForeignOwnedKeys is the keys whose file is owned by another account than the key
// directory that holds it: a file root wrote and never handed back, which root reads
// and the service account, which owns the directory, cannot. A report run as root
// says a key is held when it can read it; this says whether the control plane can.
func ForeignOwnedKeys(identityDir string, keys []SealingKeyFile) []string {
	var out []string

	for i := range keys {
		k := &keys[i]
		if k.Held != nil || k.Remote {
			continue
		}

		for _, under := range []string{sealing.Dir(identityDir), filepath.Join(sealing.Dir(identityDir),
			sealing.RetiredName)} {
			dir, derr := os.Lstat(under)
			file, ferr := os.Lstat(filepath.Join(under, sealing.FileName(k.Key.ID)))

			if derr != nil || ferr != nil {
				continue
			}

			if d, f := ownerOf(dir), ownerOf(file); d >= 0 && f >= 0 && d != f {
				out = append(out, k.Key.ID)
			}
		}
	}

	return out
}

// ownerOf is a file's owning user id, or -1 where the platform does not say.
func ownerOf(info fs.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(st.Uid)
	}

	return -1
}

// ArchiveSealingKeys writes a key archive of every key keys names, the registry of the
// ledger it is to open (a backup's, read from the copy it archived), under parent,
// beside a backup and never in it, each held to that registry's fingerprint (a key held
// in KMS is no file and is left out: it travels with nothing), and
// answers its path, whether this run wrote it (false: the same set was already
// archived there) and the retired keys it left out because no file holds them. A
// registry that names no key has nothing to archive, answered as an empty path.
func ArchiveSealingKeys(keys []alloc.SealingKey, identityDir, deployment, parent string, now time.Time) (string,
	bool, []string, error,
) {
	keys, err := LocalSealingKeys(keys)
	if err != nil {
		return "", false, nil, err
	}

	if len(keys) == 0 {
		return "", false, nil, nil
	}

	want := make([]sealing.Want, 0, len(keys))
	for i := range keys {
		k := &keys[i]
		// A RETIRED KEY IS REQUIRED WHILE THE ARCHIVED LEDGER STILL WRAPS A DATA KEY UNDER
		// IT: a ledger writer can have put one back.
		want = append(want, sealing.Want{ID: k.ID, Fingerprint: k.Fingerprint, Required: WaitedOn(*k)})
	}

	path, written, missing, err := sealing.WriteArchive(durablefile.Installer{}, sealing.Dir(identityDir),
		deployment, want, parent, now)

	// NOTHING HELD AND NOTHING WAITED ON is nothing to archive, never a failure: a
	// deployment whose key files are all retired and destroyed has no archive to keep.
	if errors.Is(err, sealing.ErrNothingHeld) && !slices.ContainsFunc(keys, WaitedOn) {
		return "", false, missing, nil
	}

	return path, written, missing, err
}

// ImportSealingKeys installs a verified key archive's keys under identityDir, each
// held to the fingerprint the ledger recorded where the ledger names it and a retired
// one among the retired keys, for a command that holds the identity directory's
// exclusion.
func ImportSealingKeys(identityDir, deployment string, archive sealing.Archive,
	ledger map[string]sealing.LedgerKey,
) (sealing.ImportResult, error) {
	return sealing.Import(durablefile.Installer{}, sealing.Dir(identityDir), deployment, archive, ledger)
}

// SealingKeyArtefacts names, relative to the identity directory, what a privileged key
// command hands back to the service account: the key directories that are real
// directories, always, since a command may make one (the retired keys' directory) and
// they are billet's own; and the regular files of ids, which the caller names only for
// keys it wrote or proved the ledger's. Only a real directory and a regular file are
// named, so a hand-back never opens what billet did not make (a FIFO where a
// directory should be, for one).
func SealingKeyArtefacts(identityDir string, ids []string) ([]string, []string) {
	var dirs, files []string

	retired := filepath.Join(sealing.DirName, sealing.RetiredName)

	for _, under := range []string{sealing.DirName, retired} {
		// NOTHING BENEATH A KEY DIRECTORY THAT IS NOT A REAL ONE: a link there would
		// lead the retired keys' directory, looked up through it, somewhere else.
		info, err := os.Lstat(filepath.Join(identityDir, under))
		if err != nil || !info.IsDir() {
			break
		}

		dirs = append(dirs, under)

		for _, id := range ids {
			// THE FIRST REGULAR FILE AN ID HAS, current before retired, which is the one
			// an import reads and verifies; never a second it did not.
			if slices.ContainsFunc(files, func(f string) bool { return filepath.Base(f) == sealing.FileName(id) }) {
				continue
			}

			name := filepath.Join(under, sealing.FileName(id))
			if fi, err := os.Lstat(filepath.Join(identityDir, name)); err == nil && fi.Mode().IsRegular() {
				files = append(files, name)
			}
		}
	}

	return dirs, files
}

// ErrKeyArchivePlacement is a key archive's destination, or a ledger archive's, where
// a copy of one directory would carry a ledger and the keys that open it.
var ErrKeyArchivePlacement = errors.New("a key archive never travels with the ledger it opens")

// PackagedBackupDir and PackagedSealingKeyBackupDir are the packaged backup unit's two
// collections: the ledger's archives, and the archives of its keys, apart.
const (
	PackagedBackupDir           = "/var/lib/billet/backups"
	PackagedSealingKeyBackupDir = "/var/lib/billet/sealing-key-backups"
)

// THE GUARANTEE is what billet can prove: the directory key archives are written into
// is not inside the identity directory, and it and every directory a ledger's archive
// is written into that billet knows of (the packaged collections; the two one command
// writes) are disjoint, neither inside the other; and neither destination is inside an
// archive of the other kind. Every path is compared as the filesystem resolves it, by
// identity where it exists, so a second spelling of a directory (a case alias on
// macOS) is the same directory, and a link that leads nowhere is refused, because what
// it names is whatever is made there next.
//
// BEYOND IT, ONE LOOK: a key collection that directly holds a deployment archive, or a
// ledger's collection that directly holds a key archive, is refused too. That look
// refuses only what it identifies; an entry it cannot read is passed over, because a
// directory an operator once wrote into as root must not stop a nightly backup. An
// archive of the other kind placed by hand further away is the operator's to keep apart.

// CheckKeyArchiveDestination refuses keys, the directory key archives are written
// into, inside the identity directory, not disjoint from a ledger collection the
// caller knows of, inside a deployment archive, or directly holding one.
func CheckKeyArchiveDestination(keys, identityDir string, ledgerCollections ...string) error {
	resolved, err := resolveExisting(keys)
	if err != nil {
		return err
	}

	identity, err := resolveExisting(identityDir)
	if err != nil {
		return err
	}

	if inside(resolved, identity) {
		return fmt.Errorf("%w: %s is inside the identity directory %s", ErrKeyArchivePlacement, keys, identityDir)
	}

	if err := disjoint(keys, resolved, "where the ledger's archives are written", ledgerCollections); err != nil {
		return err
	}

	if err := notInsideKind(keys, resolved, deployarchive.Kind); err != nil {
		return err
	}

	return holdsNoneOf(keys, resolved, deployarchive.Kind)
}

// CheckLedgerArchiveDestination refuses dest, a ledger archive's directory, inside or
// holding a key collection the caller knows of, inside a key archive, or written into a
// collection that directly holds a key archive, published or staged.
func CheckLedgerArchiveDestination(dest string, keyCollections ...string) error {
	resolved, err := resolveExisting(dest)
	if err != nil {
		return err
	}

	if err := disjoint(dest, resolved, "where key archives are kept", keyCollections); err != nil {
		return err
	}

	if err := notInsideKind(dest, resolved, sealing.ArchiveKind); err != nil {
		return err
	}

	return holdsNoneOf(dest, filepath.Dir(resolved), sealing.ArchiveKind)
}

// disjoint refuses resolved inside, or holding, any of others.
func disjoint(shown, resolved, what string, others []string) error {
	for _, other := range others {
		if other == "" {
			continue
		}

		o, err := resolveExisting(other)
		if err != nil {
			return err
		}

		if inside(resolved, o) || inside(o, resolved) {
			return fmt.Errorf("%w: %s and %s, %s, are one inside the other", ErrKeyArchivePlacement, shown, other,
				what)
		}
	}

	return nil
}

// notInsideKind refuses path when it, or a directory it is inside, is an archive of
// kind.
func notInsideKind(shown, resolved, kind string) error {
	for dir := existingPart(resolved); ; dir = filepath.Dir(dir) {
		if archiveKindOf(dir) == kind {
			return fmt.Errorf("%w: %s is inside %s, an archive of the other kind", ErrKeyArchivePlacement, shown, dir)
		}

		if parent := filepath.Dir(dir); parent == dir {
			return nil
		}
	}
}

// holdsNoneOf refuses dir when it directly holds an archive of kind. An entry it
// cannot read is passed over (see the rule above).
func holdsNoneOf(shown, dir, kind string) error {
	// THE DIRECTORY ITSELF, never the nearest one that exists: a collection not made
	// yet holds nothing, and its parent's entries are its siblings.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil //nolint:nilerr // absent holds nothing; one this account cannot list is passed over, as the rule says.
	}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}

		if child := filepath.Join(dir, e.Name()); archiveKindOf(child) == kind {
			return fmt.Errorf("%w: %s would sit with %s, an archive of the other kind", ErrKeyArchivePlacement, shown,
				child)
		}
	}

	return nil
}

// inside reports whether path is dir or below it: by identity where dir exists, so
// a second spelling of it is the same directory, and by name otherwise.
func inside(path, dir string) bool {
	if info, err := os.Stat(dir); err == nil {
		for p := existingPart(path); ; p = filepath.Dir(p) {
			if pi, err := os.Stat(p); err == nil && os.SameFile(pi, info) {
				return true
			}

			if parent := filepath.Dir(p); parent == p {
				break
			}
		}
	}

	rel, err := filepath.Rel(dir, path)

	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// existingPart is the longest prefix of path that exists.
func existingPart(path string) string {
	for p := path; ; p = filepath.Dir(p) {
		if _, err := os.Lstat(p); err == nil {
			return p
		}

		if parent := filepath.Dir(p); parent == p {
			return p
		}
	}
}

// resolveExisting is path with its longest existing prefix resolved through every
// link, and the rest appended as written. A link that leads nowhere is refused: what
// it names is whatever is created there next.
func resolveExisting(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}

	var rest []string

	for dir := abs; ; dir = filepath.Dir(dir) {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(append([]string{resolved}, rest...)...), nil
		}

		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("resolve %s: %w", dir, err)
		}

		if _, lerr := os.Lstat(dir); lerr == nil {
			return "", fmt.Errorf("%w: %s is, or passes through, a link that leads nowhere", ErrKeyArchivePlacement,
				dir)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return abs, nil
		}

		rest = append([]string{filepath.Base(dir)}, rest...)
	}
}

// stagedKeyArchive begins the name a key archive is written under before its
// manifest: the key files are there already, so it is a key archive for placement.
const stagedKeyArchive = ".staging-sealing-keys-"

// archiveKindOf is the kind of archive dir positively is: deployarchive.Kind,
// sealing.ArchiveKind (a staged one included), or empty for none, or for one whose
// manifest cannot be read or is no JSON document, which a placement look passes over.
func archiveKindOf(dir string) string {
	body, err := regularfile.ReadFile(filepath.Join(dir, deployarchive.EntryManifest), 1<<20,
		regularfile.Options{NoFollow: true})
	if err == nil {
		var head struct {
			Kind string `json:"kind"`
		}

		if json.Unmarshal(body, &head) == nil && head.Kind != "" {
			return head.Kind
		}
	}

	// A STAGED KEY ARCHIVE HAS NO MANIFEST UNTIL IT IS PUBLISHED, so its name says what
	// it is; a manifest that says otherwise is believed first.
	if strings.HasPrefix(filepath.Base(dir), stagedKeyArchive) {
		return sealing.ArchiveKind
	}

	return ""
}

// PhysicalPath is p as the filesystem resolves it: every link followed as it is
// spelt, so a ".." after a link leaves the link's target and never its name, and a
// relative path made absolute against the working directory's real path, never the
// one $PWD spells. A path that does not resolve is refused, never guessed at.
func PhysicalPath(p string) (string, error) {
	// THE SPELLING ITSELF FIRST: leaving a link's target by ".." needs search
	// permission on it, which the kernel checks and EvalSymlinks does not.
	if _, err := os.Stat(p); err != nil {
		return "", err
	}

	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}

	if filepath.IsAbs(resolved) {
		return resolved, nil
	}

	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}

	if wd, err = filepath.EvalSymlinks(wd); err != nil {
		return "", err
	}

	return filepath.Join(wd, resolved), nil
}

// CheckRestoreTarget refuses a restore whose identity directory would be inside the
// key archive it brings, or hold it.
func CheckRestoreTarget(identityDir, keyArchive string) error {
	resolved, err := resolveExisting(identityDir)
	if err != nil {
		return err
	}

	return disjoint(identityDir, resolved, "the key archive the restore brings", []string{keyArchive})
}

// SealingDeployment is the deployment whose identity directory holds cfg's keys,
// peeked and never minted: a command that seals or reads keys does not commission
// a host.
func SealingDeployment(cfg *config.Config) (string, error) {
	if cfg.Server == nil {
		return "", errors.New("sealing keys are the control plane's, and this config has no server section")
	}

	deployment, found, err := state.PeekDeploymentID(cfg.Server.IdentityDir)
	if err != nil {
		return "", err
	}

	if !found {
		return "", fmt.Errorf("%s holds no deployment identity yet; a control plane mints one the first time it starts",
			cfg.Server.IdentityDir)
	}

	return deployment, nil
}
