package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deployarchive"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/secretkeys"
)

// The custody of workspace secrets' keys (#1008): the ledger names each
// key-encryption key by id and fingerprint, and the key itself is a file under the
// identity directory. Every function here that writes a file runs under the identity
// directory's exclusion, which its caller holds, writes the file durably BEFORE the
// ledger names it, and answers the files it wrote, a failure's included, for the
// caller to hand back to the service account.

// ErrSecretKeysNotHere is a deployment whose identity lives in a store: its keys
// are kept as files under the file identity backend only so far, as a workspaces
// App's key is (#991).
var ErrSecretKeysNotHere = errors.New("workspace secrets' keys are kept as files under the file identity " +
	"backend only so far (" + config.WorkspacesAppKeyFollowUp + "), and this deployment keeps its identity in a store")

// ErrSecretKeyNotHeld is the ledger's current key not held here, or not as the
// ledger recorded it: nothing is minted or rotated over it, and it is imported.
var ErrSecretKeyNotHeld = errors.New("the ledger's current workspace secret key is not held on this host")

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
// directory and each held to the fingerprint the ledger recorded for it.
func SecretKeyRing(ctx context.Context, cfg *config.Config, deployment string, a *alloc.Allocator) secretkeys.Ring {
	return secretkeys.NewRing(cfg.Server.IdentityDir, deployment, func(id string) (string, error) {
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
func LedgerFingerprints(ctx context.Context, a *alloc.Allocator) (map[string]string, error) {
	keys, err := a.SecretKeys(ctx)
	if err != nil {
		return nil, err
	}

	out := make(map[string]string, len(keys))
	for _, k := range keys {
		out[k.ID] = k.Fingerprint
	}

	return out, nil
}

// heldAsRecorded reads a key the ledger names and holds it to the ledger's
// fingerprint.
func heldAsRecorded(identityDir, deployment string, k alloc.SecretKey) error {
	key, err := secretkeys.Read(secretkeys.Dir(identityDir), deployment, k.ID)
	if err != nil {
		return err
	}

	if secretkeys.Fingerprint(deployment, k.ID, key) != k.Fingerprint {
		return fmt.Errorf("%w: key %s", secretkeys.ErrKeyMismatch, k.ID)
	}

	return nil
}

func currentKey(ctx context.Context, a *alloc.Allocator) (alloc.SecretKey, error) {
	keys, err := a.SecretKeys(ctx)
	if err != nil {
		return alloc.SecretKey{}, err
	}

	for _, k := range keys {
		if k.State == alloc.SecretKeyCurrent {
			return k, nil
		}
	}

	return alloc.SecretKey{}, alloc.ErrNoSecretKey
}

// MintSecretKey makes the ledger's first key-encryption key when it has none, and
// answers the current key's id, whether this call made it, and the key files it
// wrote. A current key this host does not hold as the ledger recorded it is
// ErrSecretKeyNotHeld, never answered by minting. A registration that loses a race
// to another leaves its file, unnamed and never removed, and answers the winner.
func MintSecretKey(ctx context.Context, a *alloc.Allocator, identityDir, deployment, by string) (string, bool,
	[]string, error,
) {
	current, err := currentKey(ctx, a)

	switch {
	case err == nil:
		if herr := heldAsRecorded(identityDir, deployment, current); herr != nil {
			return current.ID, false, nil, fmt.Errorf("%w: key %s: %w", ErrSecretKeyNotHeld, current.ID, herr)
		}

		return current.ID, false, nil, nil
	case !errors.Is(err, alloc.ErrNoSecretKey):
		return "", false, nil, err
	}

	id, fp, err := installNewKey(identityDir, deployment)
	if err != nil {
		return "", false, nil, err
	}

	wrote := []string{id}

	if err := a.RegisterSecretKey(ctx, id, fp, by); err != nil {
		if errors.Is(err, alloc.ErrSecretKeyRefused) {
			if winner, cerr := currentKey(ctx, a); cerr == nil {
				return winner.ID, false, wrote, nil
			}
		}

		return "", false, wrote, fmt.Errorf("key %s is written to %s and not named by the ledger: %w", id,
			secretkeys.Dir(identityDir), err)
	}

	return id, true, wrote, nil
}

// RotateSecretKey makes a new key-encryption key current, re-wrapping every data key
// under it, and answers its id, how many data keys moved and the key files it wrote.
// The current key must be held here as the ledger recorded it first: a rotation is
// no way past a key that is lost. The new file is durable before the ledger names
// it; a rotation the ledger refuses leaves it unnamed.
func RotateSecretKey(ctx context.Context, a *alloc.Allocator, ring secretkeys.Ring, identityDir, by string) (
	string, int, []string, error,
) {
	current, err := currentKey(ctx, a)
	if err != nil {
		return "", 0, nil, err
	}

	if err := heldAsRecorded(identityDir, ring.Deployment(), current); err != nil {
		return "", 0, nil, fmt.Errorf("%w: key %s: %w", ErrSecretKeyNotHeld, current.ID, err)
	}

	id, fp, err := installNewKey(identityDir, ring.Deployment())
	if err != nil {
		return "", 0, nil, err
	}

	ring.Expect(id, fp)

	n, err := a.RotateSecretKey(ctx, id, fp, by, ring)
	if err != nil {
		return id, 0, []string{id}, fmt.Errorf("key %s is written to %s and not named by the ledger: %w", id,
			secretkeys.Dir(identityDir), err)
	}

	return id, n, []string{id}, nil
}

// RetireSecretKey retires a key the ledger proves wraps nothing, then moves its file
// aside, never deleting it. A key whose file is not here at all is retired in the
// ledger and answered moved false: it wraps nothing, so nothing waits on it.
func RetireSecretKey(ctx context.Context, a *alloc.Allocator, identityDir, deployment, id, by string) (bool, error) {
	if err := a.RetireSecretKey(ctx, id, by); err != nil {
		return false, err
	}

	err := secretkeys.Retire(durablefile.Installer{}, secretkeys.Dir(identityDir), deployment, id)
	if errors.Is(err, secretkeys.ErrKeyAbsent) {
		return false, nil
	}

	return err == nil, err
}

func installNewKey(identityDir, deployment string) (string, string, error) {
	id, err := secretkeys.NewID()
	if err != nil {
		return "", "", err
	}

	k, err := secretkeys.NewKey()
	if err != nil {
		return "", "", err
	}

	if err := secretkeys.Install(durablefile.Installer{}, secretkeys.Dir(identityDir), deployment, id, k); err != nil {
		return "", "", err
	}

	return id, secretkeys.Fingerprint(deployment, id, k), nil
}

// SecretKeyFile is one registered key and what this host holds of it.
type SecretKeyFile struct {
	Key alloc.SecretKey
	// Held is nil when this host's file opens as the key the ledger recorded;
	// otherwise why not: secretkeys.ErrKeyAbsent for a key no file holds,
	// secretkeys.ErrKeyMismatch for a file holding another key, anything else a file
	// that could not be read.
	Held error
}

// SecretKeysReport compares the ledger's registry with this host's key files.
type SecretKeysReport struct {
	Keys []SecretKeyFile
	// Unnamed are key files the ledger names in no row: a mint that lost its race,
	// or a key imported for another ledger.
	Unnamed []string
}

// Missing is the registered keys this host cannot open as recorded. A retired key
// is listed too: it wraps nothing, so it is reported, and nothing waits on it.
func (r SecretKeysReport) Missing() []SecretKeyFile {
	var out []SecretKeyFile

	for _, k := range r.Keys {
		if k.Held != nil {
			out = append(out, k)
		}
	}

	return out
}

// Blocking is the missing keys that still wrap data keys or are current: the ones
// values wait on.
func (r SecretKeysReport) Blocking() []SecretKeyFile {
	var out []SecretKeyFile

	for _, k := range r.Missing() {
		if k.Key.State != alloc.SecretKeyRetired {
			out = append(out, k)
		}
	}

	return out
}

// ReadSecretKeys reports, for every key the ledger names, whether this host holds it
// as the ledger recorded it, and every key file the ledger does not name. It reads as
// an observer: no lock, nothing created.
func ReadSecretKeys(ctx context.Context, a *alloc.Allocator, identityDir, deployment string) (SecretKeysReport,
	error,
) {
	keys, err := a.SecretKeys(ctx)
	if err != nil {
		return SecretKeysReport{}, err
	}

	var out SecretKeysReport

	named := map[string]bool{}

	for _, k := range keys {
		named[k.ID] = true
		out.Keys = append(out.Keys, SecretKeyFile{Key: k, Held: heldAsRecorded(identityDir, deployment, k)})
	}

	current, retired, err := secretkeys.Present(secretkeys.Dir(identityDir))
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

	return out, nil
}

// ArchiveSecretKeys writes a key archive of every key the ledger names under
// parent, beside a backup and never in it, each held to the ledger's fingerprint,
// and answers its path, whether this run wrote it (false: the same set was already
// archived there) and the retired keys it left out because no file holds them. A
// ledger that names no key has nothing to archive, answered as an empty path.
func ArchiveSecretKeys(ctx context.Context, a *alloc.Allocator, identityDir, deployment, parent string,
	now time.Time,
) (string, bool, []string, error) {
	keys, err := a.SecretKeys(ctx)
	if err != nil || len(keys) == 0 {
		return "", false, nil, err
	}

	want := make([]secretkeys.Want, 0, len(keys))
	for _, k := range keys {
		want = append(want, secretkeys.Want{ID: k.ID, Fingerprint: k.Fingerprint,
			Required: k.State != alloc.SecretKeyRetired})
	}

	return secretkeys.WriteArchive(durablefile.Installer{}, secretkeys.Dir(identityDir), deployment, want, parent, now)
}

// ImportSecretKeys installs a verified key archive's keys under identityDir, each
// held to the fingerprint the ledger recorded where the ledger names it, for a
// command that holds the identity directory's exclusion.
func ImportSecretKeys(identityDir, deployment string, archive secretkeys.Archive, ledger map[string]string) (
	secretkeys.ImportResult, error,
) {
	return secretkeys.Import(durablefile.Installer{}, secretkeys.Dir(identityDir), deployment, archive, ledger)
}

// SecretKeyArtefacts names, relative to the identity directory, the key directories
// and the files of ids that are there: what a privileged key command hands back to
// the service account.
func SecretKeyArtefacts(identityDir string, ids []string) ([]string, []string) {
	dirs := []string{secretkeys.DirName}
	retired := filepath.Join(secretkeys.DirName, secretkeys.RetiredName)

	if _, err := os.Lstat(filepath.Join(identityDir, retired)); err == nil {
		dirs = append(dirs, retired)
	}

	var files []string

	for _, id := range ids {
		for _, under := range []string{secretkeys.DirName, retired} {
			name := filepath.Join(under, secretkeys.FileName(id))
			if _, err := os.Lstat(filepath.Join(identityDir, name)); err == nil {
				files = append(files, name)
			}
		}
	}

	return dirs, files
}

// ErrKeyArchivePlacement is a key archive's destination where it would travel with
// the ledger or the identity directory.
var ErrKeyArchivePlacement = errors.New("a key archive never travels with the ledger it opens")

// CheckKeyArchiveDestination refuses a key archive's destination that a copy of the
// ledger's archives, or of the identity directory, would carry: one that is, is
// inside, or holds ledgerArchive (empty for none); one inside the identity
// directory; and one that is, or is inside, a deployment archive. Each path is
// compared as the filesystem resolves it, links in its existing part followed.
func CheckKeyArchiveDestination(dest, ledgerArchive, identityDir string) error {
	resolved, err := resolveExisting(dest)
	if err != nil {
		return err
	}

	for _, other := range []struct{ path, what string }{
		{ledgerArchive, "the ledger's archive"}, {identityDir, "the identity directory"},
	} {
		if other.path == "" {
			continue
		}

		o, err := resolveExisting(other.path)
		if err != nil {
			return err
		}

		if within(resolved, o) {
			return fmt.Errorf("%w: %s is inside %s, %s", ErrKeyArchivePlacement, dest, other.what, other.path)
		}

		if other.what == "the ledger's archive" && within(o, resolved) {
			return fmt.Errorf("%w: %s holds %s, %s, so a copy of it carries both", ErrKeyArchivePlacement, dest,
				other.what, other.path)
		}
	}

	for dir := resolved; ; dir = filepath.Dir(dir) {
		if isDeploymentArchive(dir) {
			return fmt.Errorf("%w: %s is inside the deployment archive %s", ErrKeyArchivePlacement, dest, dir)
		}

		if parent := filepath.Dir(dir); parent == dir {
			break
		}
	}

	// NOR AMONG THE LEDGER'S ARCHIVES: a directory that holds a deployment archive
	// is one a copy of the backups carries whole.
	entries, err := os.ReadDir(resolved)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("list %s: %w", dest, err)
	}

	for _, e := range entries {
		if e.IsDir() && isDeploymentArchive(filepath.Join(resolved, e.Name())) {
			return fmt.Errorf("%w: %s holds the deployment archive %s", ErrKeyArchivePlacement, dest, e.Name())
		}
	}

	return nil
}

// isDeploymentArchive reports whether dir holds a deployment archive's manifest.
func isDeploymentArchive(dir string) bool {
	if _, err := os.Lstat(filepath.Join(dir, deployarchive.EntryManifest)); err != nil {
		return false
	}

	_, err := deployarchive.ReadIdentity(dir)

	return err == nil
}

// within reports whether path is dir or below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)

	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveExisting is path with its longest existing prefix resolved through every
// link, and the rest appended as written.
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

		parent := filepath.Dir(dir)
		if parent == dir {
			return abs, nil
		}

		rest = append([]string{filepath.Base(dir)}, rest...)
	}
}
