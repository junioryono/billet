package secretkeys

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
)

// A key archive carries a deployment's key-encryption keys between hosts: to a
// standby that has to open values after a promotion, and beside a backup, never in
// it. THE LEDGER AND ITS KEYS NEVER TRAVEL IN ONE ARCHIVE: a deployment archive holds
// the ledger and no key, and a key archive the keys and no ledger, so a copy of either
// alone opens no value.
//
// It is a directory of the key files exactly as billet wrote them, each 0600, and a
// manifest written last that names the deployment and each key's digest and size. A
// reader holds every file to the manifest and every key file to the reader's own
// deployment, so an archive of another deployment, a substituted file and a missing
// one are each refused, and nothing of a key is ever quoted.

// ArchiveKind is stamped in a key archive's manifest, so nothing else is read as one.
const ArchiveKind = "billet-secret-keys"

// archiveSchema is the manifest's shape; a reader refuses any other.
const archiveSchema = 1

// ArchiveManifestName is the manifest's file name in a key archive.
const ArchiveManifestName = "manifest.json"

// maxArchiveManifest bounds the manifest a reader reads.
const maxArchiveManifest = 1 << 20

// ArchiveManifest is what a key archive says it holds.
type ArchiveManifest struct {
	Kind       string       `json:"kind"`
	Schema     int          `json:"schema"`
	Deployment string       `json:"deployment"`
	CreatedAt  time.Time    `json:"created_at"`
	Keys       []ArchiveKey `json:"keys"`
}

// ArchiveKey is one key file in an archive: its id, and its file's digest and size.
type ArchiveKey struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// ArchiveName is the directory name for an archive of exactly this key set: two
// archives of the same keys share it, so a backup that finds it already written has
// nothing new to write.
func ArchiveName(keys []ArchiveKey) string {
	sorted := slices.Clone(keys)
	slices.SortFunc(sorted, func(a, b ArchiveKey) int { return strings.Compare(a.ID, b.ID) })

	h := sha256.New()
	for _, k := range sorted {
		fmt.Fprintf(h, "%s %s %d\n", k.ID, k.SHA256, k.Size)
	}

	return "secret-keys-" + hex.EncodeToString(h.Sum(nil))[:16]
}

// Collect reads every key ids names from dir, or its retired keys, held to the
// deployment, and answers each file's bytes and its archive entry. A key no file
// holds refuses the whole set: an archive missing one key opens fewer values than
// the ledger it is meant to stand beside.
func Collect(dir, deployment string, ids []string) (map[string][]byte, []ArchiveKey, error) {
	bodies := make(map[string][]byte, len(ids))
	entries := make([]ArchiveKey, 0, len(ids))

	for _, id := range ids {
		if _, seen := bodies[id]; seen {
			continue
		}

		_, body, err := readFile(dir, deployment, id)
		if err != nil {
			return nil, nil, err
		}

		sum := sha256.Sum256(body)
		bodies[id] = body
		entries = append(entries, ArchiveKey{ID: id, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body))})
	}

	slices.SortFunc(entries, func(a, b ArchiveKey) int { return strings.Compare(a.ID, b.ID) })

	return bodies, entries, nil
}

// WriteArchive writes the keys ids names, read from dir, into a new archive named
// for the set under parent, which it creates 0700. An archive of the same set
// already there is verified and answered unchanged (written false); anything else
// at that name is refused. The manifest is written last, so a reader never takes a
// half-written archive for a whole one. It answers the archive's path and whether
// this call wrote it.
func WriteArchive(inst durablefile.Installer, dir, deployment string, ids []string, parent string, now time.Time) (
	string, bool, error,
) {
	if len(ids) == 0 {
		return "", false, errors.New("secretkeys: an archive of no keys is not written")
	}

	bodies, entries, err := Collect(dir, deployment, ids)
	if err != nil {
		return "", false, err
	}

	if err := EnsureDir(inst, parent); err != nil {
		return "", false, err
	}

	path := filepath.Join(parent, ArchiveName(entries))

	switch err := os.Mkdir(path, dirMode); {
	case errors.Is(err, fs.ErrExist):
		m, _, rerr := ReadArchive(path, deployment)
		if rerr != nil {
			return path, false, fmt.Errorf("secretkeys: %s is already there and is not a whole archive of "+
				"these keys: %w", path, rerr)
		}

		if !slices.Equal(m.Keys, entries) {
			return path, false, fmt.Errorf("secretkeys: %s is already there and holds other keys", path)
		}

		return path, false, nil
	case err != nil:
		return "", false, fmt.Errorf("secretkeys: create %s: %w", path, err)
	}

	for _, e := range entries {
		body := bodies[e.ID]

		if _, err := inst.InstallNew(path, FileName(e.ID), fileMode, func(w io.Writer) error {
			_, werr := w.Write(body)

			return werr
		}); err != nil {
			return path, false, fmt.Errorf("secretkeys: write key %s into %s: %w", e.ID, path, err)
		}
	}

	manifest, err := json.MarshalIndent(ArchiveManifest{
		Kind: ArchiveKind, Schema: archiveSchema, Deployment: deployment, CreatedAt: now.UTC(), Keys: entries,
	}, "", "  ")
	if err != nil {
		return path, false, fmt.Errorf("secretkeys: render the manifest: %w", err)
	}

	if _, err := inst.InstallNew(path, ArchiveManifestName, fileMode, func(w io.Writer) error {
		_, werr := w.Write(append(manifest, '\n'))

		return werr
	}); err != nil {
		return path, false, fmt.Errorf("secretkeys: write %s's manifest: %w", path, err)
	}

	if err := inst.SyncDirectory(parent); err != nil {
		return path, false, fmt.Errorf("secretkeys: commit %s: %w", path, err)
	}

	return path, true, nil
}

// ReadArchive reads and verifies a key archive for deployment: its manifest, and
// every key file it names against the manifest and the deployment. It answers each
// file's bytes. Nothing beyond the manifest's names is read, and nothing of a key is
// quoted.
func ReadArchive(src, deployment string) (ArchiveManifest, map[string][]byte, error) {
	body, err := regularfile.ReadFile(filepath.Join(src, ArchiveManifestName), maxArchiveManifest,
		regularfile.Options{NoFollow: true})
	if err != nil {
		return ArchiveManifest{}, nil, fmt.Errorf("secretkeys: read %s's manifest: %w", src, err)
	}

	var m ArchiveManifest

	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&m); err != nil || dec.More() {
		return ArchiveManifest{}, nil, fmt.Errorf("secretkeys: %s's manifest is not a key archive's", src)
	}

	switch {
	case m.Kind != ArchiveKind:
		return ArchiveManifest{}, nil, fmt.Errorf("secretkeys: %s is not a key archive", src)
	case m.Schema != archiveSchema:
		return ArchiveManifest{}, nil, fmt.Errorf("secretkeys: %s is a key archive of schema %d, and this "+
			"billet reads schema %d", src, m.Schema, archiveSchema)
	case m.Deployment != deployment:
		return ArchiveManifest{}, nil, fmt.Errorf("%w: %s holds deployment %s's keys, and this is %s",
			ErrNotThisDeployment, src, m.Deployment, deployment)
	case len(m.Keys) == 0:
		return ArchiveManifest{}, nil, fmt.Errorf("secretkeys: %s names no key", src)
	}

	bodies := make(map[string][]byte, len(m.Keys))

	for _, k := range m.Keys {
		if CheckID(k.ID) != nil || bodies[k.ID] != nil {
			return ArchiveManifest{}, nil, fmt.Errorf("secretkeys: %s names a key that is no key's id, or one twice",
				src)
		}

		path := filepath.Join(src, FileName(k.ID))

		f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
		if err != nil {
			return ArchiveManifest{}, nil, fmt.Errorf("secretkeys: open %s: %w", path, err)
		}

		body, rerr := regularfile.ReadAllLimited(f, path, maxKeyFile)
		_ = f.Close()

		if rerr != nil {
			return ArchiveManifest{}, nil, fmt.Errorf("secretkeys: read %s: %w", path, rerr)
		}

		if info.Mode().Perm()&0o077 != 0 {
			return ArchiveManifest{}, nil, fmt.Errorf("secretkeys: %s is mode %o; a key file is its owner's "+
				"alone (0600)", path, info.Mode().Perm())
		}

		sum := sha256.Sum256(body)
		if int64(len(body)) != k.Size || hex.EncodeToString(sum[:]) != k.SHA256 {
			return ArchiveManifest{}, nil, fmt.Errorf("secretkeys: %s is not the file the manifest names", path)
		}

		if _, err := Decode(body, deployment, k.ID); err != nil {
			return ArchiveManifest{}, nil, fmt.Errorf("%s: %w", path, err)
		}

		bodies[k.ID] = body
	}

	return m, bodies, nil
}

// ImportResult is what an import did with each key.
type ImportResult struct {
	// Installed are the keys written into the key directory.
	Installed []string
	// Already are the keys the directory, or its retired keys, already held, byte
	// for byte.
	Already []string
}

// Import installs every key of the archive at src that dir does not hold, after the
// whole archive is verified for deployment. A key dir already holds with the same
// bytes is answered already; with other bytes, the import refuses before it writes
// anything: two different keys under one id is a mistake an operator decides, and
// billet never writes over a key. The caller holds the identity directory's
// exclusion.
func Import(inst durablefile.Installer, dir, deployment, src string) (ImportResult, error) {
	m, bodies, err := ReadArchive(src, deployment)
	if err != nil {
		return ImportResult{}, err
	}

	var out ImportResult

	var install []string

	for _, k := range m.Keys {
		_, held, err := readFile(dir, deployment, k.ID)

		switch {
		case errors.Is(err, ErrKeyAbsent):
			install = append(install, k.ID)
		case err != nil:
			return ImportResult{}, fmt.Errorf("secretkeys: key %s is here and could not be read, so nothing is "+
				"imported: %w", k.ID, err)
		case !bytes.Equal(held, bodies[k.ID]):
			return ImportResult{}, fmt.Errorf("secretkeys: key %s is here already with other bytes; nothing is "+
				"imported, and neither is replaced", k.ID)
		default:
			out.Already = append(out.Already, k.ID)
		}
	}

	if len(install) > 0 {
		if err := EnsureDir(inst, dir); err != nil {
			return ImportResult{}, err
		}
	}

	for _, id := range install {
		body := bodies[id]

		if _, err := inst.InstallNew(dir, FileName(id), fileMode, func(w io.Writer) error {
			_, werr := w.Write(body)

			return werr
		}); err != nil {
			return out, fmt.Errorf("secretkeys: install key %s: %w", id, err)
		}

		out.Installed = append(out.Installed, id)
	}

	return out, nil
}
