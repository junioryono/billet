package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/secretkeys"
)

// The custody of workspace secrets' keys (#1008): the ledger names each
// key-encryption key by id, and the key itself is a file under the identity
// directory. Every function here that writes a file runs under the identity
// directory's exclusion, which its caller holds, and writes the file durably BEFORE
// the ledger names it: a ledger never names a key no durable file holds.

// ErrSecretKeysNotHere is a deployment whose identity lives in a store: its keys
// are kept as files under the file identity backend only so far, as a workspaces
// App's key is (#991).
var ErrSecretKeysNotHere = errors.New("workspace secrets' keys are kept as files under the file identity " +
	"backend only so far (" + config.WorkspacesAppKeyFollowUp + "), and this deployment keeps its identity in a store")

// SecretKeysHere refuses a deployment whose identity is not kept as files.
func SecretKeysHere(cfg *config.Config) error {
	if cfg.Server == nil {
		return errors.New("workspace secrets' keys are the control plane's, and this config has no server section")
	}

	if cfg.Server.IdentityBackendKind() != config.IdentityFile {
		return ErrSecretKeysNotHere
	}

	return nil
}

// SecretKeyRing is the ring of this deployment's keys, read from its identity
// directory.
func SecretKeyRing(cfg *config.Config, deployment string) *secretkeys.Ring {
	return secretkeys.NewRing(cfg.Server.IdentityDir, deployment)
}

// MintSecretKey makes the ledger's first key-encryption key when it has none, and
// answers the current one either way: the file is installed durably, then the
// ledger names it. A registration that loses a race to another leaves its file,
// unnamed and never removed, and answers the winner's key. It answers the current
// key's id and whether this call made it.
func MintSecretKey(ctx context.Context, a *alloc.Allocator, identityDir, deployment, by string) (string, bool,
	error,
) {
	current, err := a.CurrentSecretKey(ctx)
	if err == nil {
		return current, false, nil
	}

	if !errors.Is(err, alloc.ErrNoSecretKey) {
		return "", false, err
	}

	id, err := installNewKey(identityDir, deployment)
	if err != nil {
		return "", false, err
	}

	if err := a.RegisterSecretKey(ctx, id, by); err != nil {
		if errors.Is(err, alloc.ErrSecretKeyRefused) {
			current, cerr := a.CurrentSecretKey(ctx)
			if cerr == nil {
				return current, false, nil
			}
		}

		return "", false, fmt.Errorf("key %s is written to %s and not named by the ledger: %w", id,
			secretkeys.Dir(identityDir), err)
	}

	return id, true, nil
}

// RotateSecretKey makes a new key-encryption key current, re-wrapping every data key
// under it, and answers its id and how many data keys moved. The new file is durable
// before the ledger names it; a rotation the ledger refuses leaves it unnamed.
func RotateSecretKey(ctx context.Context, a *alloc.Allocator, ring *secretkeys.Ring, identityDir, by string) (
	string, int, error,
) {
	id, err := installNewKey(identityDir, ring.Deployment())
	if err != nil {
		return "", 0, err
	}

	n, err := a.RotateSecretKey(ctx, id, by, ring)
	if err != nil {
		return id, 0, fmt.Errorf("key %s is written to %s and not named by the ledger: %w", id,
			secretkeys.Dir(identityDir), err)
	}

	return id, n, nil
}

// RetireSecretKey retires a key the ledger proves wraps nothing, then moves its file
// aside, never deleting it.
func RetireSecretKey(ctx context.Context, a *alloc.Allocator, identityDir, id, by string) error {
	if err := a.RetireSecretKey(ctx, id, by); err != nil {
		return err
	}

	return secretkeys.Retire(durablefile.Installer{}, secretkeys.Dir(identityDir), id)
}

func installNewKey(identityDir, deployment string) (string, error) {
	id, err := secretkeys.NewID()
	if err != nil {
		return "", err
	}

	k, err := secretkeys.NewKey()
	if err != nil {
		return "", err
	}

	if err := secretkeys.Install(durablefile.Installer{}, secretkeys.Dir(identityDir), deployment, id, k); err != nil {
		return "", err
	}

	return id, nil
}

// SecretKeyFile is one registered key and what this host holds of it.
type SecretKeyFile struct {
	Key alloc.SecretKey
	// Held is nil when this host's file opens as the key; otherwise why not, with
	// secretkeys.ErrKeyAbsent for a key no file holds.
	Held error
}

// SecretKeysReport compares the ledger's registry with this host's key files.
type SecretKeysReport struct {
	Keys []SecretKeyFile
	// Unnamed are key files the ledger names in no row: a mint that lost its race,
	// or a key imported for another ledger.
	Unnamed []string
}

// Missing is the registered keys this host cannot open.
func (r SecretKeysReport) Missing() []SecretKeyFile {
	var out []SecretKeyFile

	for _, k := range r.Keys {
		if k.Held != nil {
			out = append(out, k)
		}
	}

	return out
}

// ReadSecretKeys reports, for every key the ledger names, whether this host holds
// it, and every key file the ledger does not name. It reads as an observer: no lock,
// nothing created.
func ReadSecretKeys(ctx context.Context, a *alloc.Allocator, identityDir, deployment string) (SecretKeysReport,
	error,
) {
	keys, err := a.SecretKeys(ctx)
	if err != nil {
		return SecretKeysReport{}, err
	}

	dir := secretkeys.Dir(identityDir)

	var out SecretKeysReport

	named := map[string]bool{}

	for _, k := range keys {
		named[k.ID] = true
		_, held := secretkeys.Read(dir, deployment, k.ID)
		out.Keys = append(out.Keys, SecretKeyFile{Key: k, Held: held})
	}

	current, retired, err := secretkeys.Present(dir)
	if err != nil {
		return out, err
	}

	for _, id := range slices.Concat(current, retired) {
		if !named[id] {
			out.Unnamed = append(out.Unnamed, id)
		}
	}

	return out, nil
}

// ArchiveSecretKeys writes a key archive of every key the ledger names under
// parent, beside a backup and never in it, and answers its path and whether this
// run wrote it (false: the same set was already archived there). A ledger that names
// no key has nothing to archive, answered as an empty path.
func ArchiveSecretKeys(ctx context.Context, a *alloc.Allocator, identityDir, deployment, parent string,
	now time.Time,
) (string, bool, error) {
	keys, err := a.SecretKeys(ctx)
	if err != nil || len(keys) == 0 {
		return "", false, err
	}

	ids := make([]string, 0, len(keys))
	for _, k := range keys {
		ids = append(ids, k.ID)
	}

	return secretkeys.WriteArchive(durablefile.Installer{}, secretkeys.Dir(identityDir), deployment, ids, parent, now)
}
