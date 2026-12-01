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
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deployarchive"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/secretkeys"
	"github.com/junioryono/billet/internal/state"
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
//
// READ APART FROM ANY TRANSACTION THE RING SERVES: a ring asked inside a write reads
// the ledger through its reader pool, which is sound because a fingerprint, once
// recorded, is never changed by any query billet has.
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

// LedgerKeys is what the ledger recorded of every key it names, for an import: its
// fingerprint, and whether it is retired.
func LedgerKeys(ctx context.Context, a *alloc.Allocator) (map[string]secretkeys.LedgerKey, error) {
	keys, err := a.SecretKeys(ctx)
	if err != nil {
		return nil, err
	}

	return LedgerKeysOf(keys), nil
}

// LedgerKeysOf is LedgerKeys over a registry already read.
func LedgerKeysOf(keys []alloc.SecretKey) map[string]secretkeys.LedgerKey {
	out := make(map[string]secretkeys.LedgerKey, len(keys))
	for _, k := range keys {
		out[k.ID] = secretkeys.LedgerKey{Fingerprint: k.Fingerprint, Retired: k.State == alloc.SecretKeyRetired}
	}

	return out
}

// PeekSecretKeys reads the ledger's registry of keys without opening the ledger as
// anything that creates, locks, claims, migrates or writes, for a restore that has just
// put a ledger back and must not change it before its first start. behind is a ledger
// of an older schema, which the control plane migrates at that start and whose
// registry is not read here.
func PeekSecretKeys(ctx context.Context, cfg *config.Config) ([]alloc.SecretKey, bool, error) {
	var (
		applied []state.AppliedMigration
		records []state.SecretKeyRecord
	)

	if cfg.Server.LedgerBackend() == config.StatePostgres {
		dsn, err := LedgerDSN(cfg)
		if err != nil {
			return nil, false, err
		}

		peeked, err := state.PeekPostgresLedger(ctx, dsn)
		if err != nil {
			return nil, false, err
		}

		if applied = peeked.Migrations; !atSchema(applied) {
			return nil, true, nil
		}

		if records, err = state.PeekPostgresSecretKeys(ctx, dsn); err != nil {
			return nil, false, err
		}
	} else {
		path := state.LedgerPath(cfg.Server.IdentityDir)

		peeked, err := state.PeekMigrations(ctx, path)
		if err != nil {
			return nil, false, err
		}

		if applied = peeked; !atSchema(applied) {
			return nil, true, nil
		}

		if records, err = state.PeekSecretKeys(ctx, path); err != nil {
			return nil, false, err
		}
	}

	keys := make([]alloc.SecretKey, 0, len(records))
	for _, r := range records {
		keys = append(keys, alloc.SecretKey{ID: r.ID, Fingerprint: r.Fingerprint, State: alloc.SecretKeyState(r.State)})
	}

	return keys, false, nil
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
// touched: written, or the current key's proved held here, whose ownership a
// privileged caller repairs too (a run that died between naming a key and handing it
// back left it root's). A current key this host does not hold as the ledger recorded
// it is ErrSecretKeyNotHeld, never answered by minting. A registration that loses a
// race to another leaves its file, unnamed and never removed, and answers the winner
// only once the winner is proved held here too.
func MintSecretKey(ctx context.Context, a *alloc.Allocator, identityDir, deployment, by string) (string, bool,
	[]string, error,
) {
	current, err := currentKey(ctx, a)

	switch {
	case err == nil:
		if herr := heldAsRecorded(identityDir, deployment, current); herr != nil {
			return current.ID, false, nil, fmt.Errorf("%w: key %s: %w", ErrSecretKeyNotHeld, current.ID, herr)
		}

		return current.ID, false, []string{current.ID}, nil
	case !errors.Is(err, alloc.ErrNoSecretKey):
		return "", false, nil, err
	}

	id, fp, err := installNewKey(identityDir, deployment)
	if err != nil {
		return "", false, touchedOnFailure(id), err
	}

	wrote := []string{id}

	if err := a.RegisterSecretKey(ctx, id, fp, by); err != nil {
		if winner, cerr := currentKey(ctx, a); errors.Is(err, alloc.ErrSecretKeyRefused) && cerr == nil {
			if herr := heldAsRecorded(identityDir, deployment, winner); herr != nil {
				return winner.ID, false, wrote, fmt.Errorf("%w: key %s, made by another run: %w", ErrSecretKeyNotHeld,
					winner.ID, herr)
			}

			return winner.ID, false, append(wrote, winner.ID), nil
		}

		return "", false, wrote, fmt.Errorf("key %s is written to %s and not named by the ledger: %w", id,
			secretkeys.Dir(identityDir), err)
	}

	return id, true, wrote, nil
}

// touchedOnFailure is the key a failed install published anyway, for its hand-back.
func touchedOnFailure(id string) []string {
	if id == "" {
		return nil
	}

	return []string{id}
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
		return "", 0, touchedOnFailure(id), err
	}

	ring.Expect(id, fp)

	n, err := a.RotateSecretKey(ctx, current.ID, id, fp, by, ring)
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

	fingerprints, err := LedgerFingerprints(ctx, a)
	if err != nil {
		return false, err
	}

	err = secretkeys.Retire(durablefile.Installer{}, secretkeys.Dir(identityDir), deployment, id, fingerprints[id])
	if errors.Is(err, secretkeys.ErrKeyAbsent) {
		return false, nil
	}

	return err == nil, err
}

// installNewKey writes a new key's file and answers its id and fingerprint. A failure
// answers the id still when the file was published before it failed, so the caller
// hands it back.
func installNewKey(identityDir, deployment string) (string, string, error) {
	id, err := secretkeys.NewID()
	if err != nil {
		return "", "", err
	}

	k, err := secretkeys.NewKey()
	if err != nil {
		return "", "", err
	}

	dir := secretkeys.Dir(identityDir)

	if err := secretkeys.Install(durablefile.Installer{}, dir, deployment, id, k); err != nil {
		if body, eerr := secretkeys.Encode(deployment, id, k); eerr == nil && secretkeys.Published(dir, id, body) {
			return id, "", err
		}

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

	return CompareSecretKeys(keys, identityDir, deployment)
}

// CompareSecretKeys is ReadSecretKeys over a registry already read.
func CompareSecretKeys(keys []alloc.SecretKey, identityDir, deployment string) (SecretKeysReport, error) {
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
// held to the fingerprint the ledger recorded where the ledger names it and a retired
// one among the retired keys, for a command that holds the identity directory's
// exclusion.
func ImportSecretKeys(identityDir, deployment string, archive secretkeys.Archive,
	ledger map[string]secretkeys.LedgerKey,
) (secretkeys.ImportResult, error) {
	return secretkeys.Import(durablefile.Installer{}, secretkeys.Dir(identityDir), deployment, archive, ledger)
}

// SecretKeyArtefacts names, relative to the identity directory, the files of ids that
// are there and the key directories that hold them: what a privileged key command
// hands back to the service account. Nothing touched names nothing, and only a real
// directory and a regular file are named, so a hand-back never opens what billet did
// not make (a FIFO where a directory should be, for one).
func SecretKeyArtefacts(identityDir string, ids []string) ([]string, []string) {
	var dirs, files []string

	retired := filepath.Join(secretkeys.DirName, secretkeys.RetiredName)

	for _, under := range []string{secretkeys.DirName, retired} {
		var here []string

		for _, id := range ids {
			name := filepath.Join(under, secretkeys.FileName(id))
			if info, err := os.Lstat(filepath.Join(identityDir, name)); err == nil && info.Mode().IsRegular() {
				here = append(here, name)
			}
		}

		if len(here) == 0 {
			continue
		}

		files = append(files, here...)

		for _, d := range []string{secretkeys.DirName, under} {
			if info, err := os.Lstat(filepath.Join(identityDir, d)); err == nil && info.IsDir() &&
				!slices.Contains(dirs, d) {
				dirs = append(dirs, d)
			}
		}
	}

	return dirs, files
}

// ErrKeyArchivePlacement is a key archive's destination where it would travel with
// the ledger or the identity directory.
var ErrKeyArchivePlacement = errors.New("a key archive never travels with the ledger it opens")

// CheckKeyArchiveDestination refuses a key archive's destination that a copy of the
// ledger's archives, or of the identity directory, would carry: one inside the
// identity directory; one that is, is inside, or holds a path of protect (the ledger
// archive a backup writes, the packaged collection of them); and one inside any
// directory that holds a deployment archive, which a copy of that directory carries
// whole.
//
// AS THE FILESYSTEM RESOLVES IT: links in the destination's existing part are followed,
// and one that leads nowhere is refused, because what it would name is decided by
// whatever is created there later (a backup's own archive, for one). Each path that
// exists is compared by its identity, so a second spelling of a directory (a case
// alias on macOS) is the same directory. A backup checks again once its ledger
// archive is written, when that archive is a directory with an identity of its own.
func CheckKeyArchiveDestination(dest, identityDir string, protect ...string) error {
	resolved, err := resolveExisting(dest)
	if err != nil {
		return err
	}

	for _, other := range append([]string{identityDir}, protect...) {
		if other == "" {
			continue
		}

		o, err := resolveExisting(other)
		if err != nil {
			return err
		}

		if inside(resolved, o) {
			return fmt.Errorf("%w: %s is inside %s", ErrKeyArchivePlacement, dest, other)
		}

		if other != identityDir && inside(o, resolved) {
			return fmt.Errorf("%w: %s holds %s, so a copy of it carries both", ErrKeyArchivePlacement, dest, other)
		}
	}

	// NOR IN, OR AMONG, THE LEDGER'S ARCHIVES: no directory on the destination's way
	// down holds a deployment archive, the destination itself included.
	for dir := existingPart(resolved); ; dir = filepath.Dir(dir) {
		if err := holdsNoDeploymentArchive(dest, dir); err != nil {
			return err
		}

		if parent := filepath.Dir(dir); parent == dir {
			return nil
		}
	}
}

// holdsNoDeploymentArchive refuses dir when it is a deployment archive or holds one.
func holdsNoDeploymentArchive(dest, dir string) error {
	if archive, err := isDeploymentArchive(dir); archive || err != nil {
		return fmt.Errorf("%w: %s is inside %s, a deployment archive or one billet cannot tell is not",
			ErrKeyArchivePlacement, dest, dir)
	}

	// A DIRECTORY THIS ACCOUNT CANNOT LIST is not taken for a collection of archives:
	// every root-owned directory on the way down would refuse an operator's export
	// otherwise. The packaged backup runs as root, which can.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil //nolint:nilerr // an unlistable directory is skipped, as said above.
	}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}

		if archive, err := isDeploymentArchive(filepath.Join(dir, e.Name())); archive || err != nil {
			return fmt.Errorf("%w: %s is inside %s, which holds %s, a deployment archive or one billet cannot tell "+
				"is not", ErrKeyArchivePlacement, dest, dir, e.Name())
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

// isDeploymentArchive reports whether dir holds a deployment archive's manifest:
// one whose kind is a deployment backup's. A manifest that is there and cannot be
// read is could-not-tell, answered as an error; a key archive's, or any other
// document's, is no deployment archive.
func isDeploymentArchive(dir string) (bool, error) {
	kind, err := manifestKind(dir)

	return kind == deployarchive.Kind, err
}

// isKeyArchive reports whether dir holds a key archive's manifest, staged or
// published.
func isKeyArchive(dir string) (bool, error) {
	kind, err := manifestKind(dir)

	return kind == secretkeys.ArchiveKind, err
}

// manifestKind is the kind a manifest in dir names: empty for none there, or in a
// directory this account cannot search, or one that is no JSON document, and an error
// for one that is there and cannot be read.
func manifestKind(dir string) (string, error) {
	path := filepath.Join(dir, deployarchive.EntryManifest)

	if _, err := os.Lstat(path); err != nil {
		return "", nil //nolint:nilerr // absent, or in a directory this account cannot search: see holdsNoDeploymentArchive.
	}

	body, err := regularfile.ReadFile(path, 1<<20, regularfile.Options{NoFollow: true})
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}

	var head struct {
		Kind string `json:"kind"`
	}

	if err := json.Unmarshal(body, &head); err != nil {
		return "", nil //nolint:nilerr // a document that is no JSON is no archive's manifest.
	}

	return head.Kind, nil
}

// belowEntries and belowDepth bound the walk below a key archive's destination:
// entries looked at, and how many directories down.
const (
	belowEntries = 10000
	belowDepth   = 4
)

// HoldsNoDeploymentArchiveBelow refuses a key archive's destination that already
// holds a deployment archive anywhere below it, to belowDepth directories down: a copy
// of the destination would carry both. A tree too large to look through, or one that
// cannot be listed, is refused as could-not-tell, never taken for one that holds none.
func HoldsNoDeploymentArchiveBelow(dest string) error {
	root, err := resolveExisting(dest)
	if err != nil {
		return err
	}

	if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	seen := 0

	var walk func(dir string, depth int) error

	walk = func(dir string, depth int) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("%w: %s cannot be listed, so whether it holds a deployment archive cannot be told: %w",
				ErrKeyArchivePlacement, dir, err)
		}

		for _, e := range entries {
			seen++

			if seen > belowEntries {
				return fmt.Errorf("%w: %s holds more than %d entries, too many to tell that no deployment archive "+
					"is among them", ErrKeyArchivePlacement, dest, belowEntries)
			}

			if !e.IsDir() {
				continue
			}

			child := filepath.Join(dir, e.Name())

			if archive, err := isDeploymentArchive(child); archive || err != nil {
				return fmt.Errorf("%w: %s holds %s, a deployment archive or one billet cannot tell is not",
					ErrKeyArchivePlacement, dest, child)
			}

			if depth+1 < belowDepth {
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
		}

		return nil
	}

	return walk(root, 0)
}

// CheckLedgerArchiveDestination refuses a ledger archive's destination that is
// inside a directory holding key archives, or is inside or holds a path of protect
// (the packaged directory of key archives): a copy of that directory would carry the
// ledger with the keys that open it. It is the key archive check's mirror, for
// `billet local backup --out`.
func CheckLedgerArchiveDestination(dest string, protect ...string) error {
	resolved, err := resolveExisting(dest)
	if err != nil {
		return err
	}

	for _, other := range protect {
		if other == "" {
			continue
		}

		o, err := resolveExisting(other)
		if err != nil {
			return err
		}

		if inside(resolved, o) || inside(o, resolved) {
			return fmt.Errorf("%w: the ledger's archive %s and %s, where key archives are kept, are one inside the "+
				"other", ErrKeyArchivePlacement, dest, other)
		}
	}

	for dir := existingPart(resolved); ; dir = filepath.Dir(dir) {
		if keys, err := holdsKeyArchive(dir); keys || err != nil {
			return fmt.Errorf("%w: the ledger's archive %s would be inside %s, which holds key archives or one "+
				"billet cannot tell is not", ErrKeyArchivePlacement, dest, dir)
		}

		if parent := filepath.Dir(dir); parent == dir {
			return nil
		}
	}
}

// holdsKeyArchive reports whether dir is, or directly holds, a key archive.
func holdsKeyArchive(dir string) (bool, error) {
	if keys, err := isKeyArchive(dir); keys || err != nil {
		return keys, err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, nil //nolint:nilerr // a directory this account cannot list, as holdsNoDeploymentArchive.
	}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}

		if keys, err := isKeyArchive(filepath.Join(dir, e.Name())); keys || err != nil {
			return keys, err
		}
	}

	return false, nil
}
