package sealing

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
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
// manifest written last that names the deployment and each key's digest, size and
// fingerprint. A reader holds every file to the manifest and every key file to the
// reader's own deployment and to its fingerprint, and an import holds each key to the
// fingerprint the ledger recorded, so an archive of another deployment, a substituted
// or damaged file and a missing one are each refused, and nothing of a key is ever
// quoted.

// ArchiveKind is stamped in a key archive's manifest, so nothing else is read as one.
const ArchiveKind = "billet-sealing-keys"

// archiveSchema is the manifest's shape; a reader refuses any other.
const archiveSchema = 1

// ArchiveManifestName is the manifest's file name in a key archive.
const ArchiveManifestName = "manifest.json"

// maxArchiveManifest bounds the manifest a reader reads.
const maxArchiveManifest = 1 << 20

// stagingPrefix begins the name an archive is written under before it is published;
// a crash leaves one behind, which no reader takes for an archive.
const stagingPrefix = ".staging-"

// ArchiveManifest is what a key archive says it holds.
type ArchiveManifest struct {
	Kind       string       `json:"kind"`
	Schema     int          `json:"schema"`
	Deployment string       `json:"deployment"`
	CreatedAt  time.Time    `json:"created_at"`
	Keys       []ArchiveKey `json:"keys"`
}

// ArchiveKey is one key file in an archive: its id, its file's digest and size, and
// the key's fingerprint, which commits to the key and reveals nothing of it.
type ArchiveKey struct {
	ID          string `json:"id"`
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	Fingerprint string `json:"fingerprint"`
}

// KeyFiles is key files' contents by id, read for an archive or from one.
//
// IT REDACTS ITSELF ON EVERY RENDERING, on a value receiver: a key file is the key in
// hexadecimal. Its files are behind a private pointer, so a rendering with its
// methods turned off (an Archive's unexported field, a verb that does not fit) shows a
// pointer and never a file.
type KeyFiles struct{ p **keyFiles } // two pointers deep, as Key says

type keyFiles struct{ files map[string][]byte }

func newKeyFiles(files map[string][]byte) KeyFiles {
	p := &keyFiles{files: files}

	return KeyFiles{p: &p}
}

// body is one key file's bytes, or nil.
func (f KeyFiles) body(id string) []byte {
	if f.p == nil || *f.p == nil {
		return nil
	}

	return (*f.p).files[id]
}

// Len is how many key files it holds.
func (f KeyFiles) Len() int {
	if f.p == nil || *f.p == nil {
		return 0
	}

	return len((*f.p).files)
}

func (f KeyFiles) redacted() string { return fmt.Sprintf("[%d redacted key files]", f.Len()) }

// String covers %v and %s.
func (f KeyFiles) String() string { return f.redacted() }

// GoString covers %#v.
func (f KeyFiles) GoString() string { return f.redacted() }

// Format covers every other verb.
func (f KeyFiles) Format(s fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(s, f.redacted())
}

// MarshalJSON renders the redaction.
func (f KeyFiles) MarshalJSON() ([]byte, error) { return json.Marshal(f.redacted()) }

// LogValue is the slog-safe rendering.
func (f KeyFiles) LogValue() slog.Value { return slog.StringValue(f.redacted()) }

// Archive is a key archive read and verified for one deployment.
//
// WHAT WAS VERIFIED IS PRIVATE: Manifest is a copy for display, and Import reads only
// the deployment, the entries and the bytes ReadArchive verified, never the exported
// copy a caller could change. IT REDACTS ITSELF ON EVERY RENDERING, on a value
// receiver: fmt never calls a method on an unexported field, so the key files' own
// redaction does not run inside an Archive's.
type Archive struct {
	Path     string
	Manifest ArchiveManifest

	deployment string
	keys       []ArchiveKey
	files      KeyFiles
}

func (a Archive) redacted() string {
	return fmt.Sprintf("key archive %s of deployment %s: %d redacted key files", a.Path, a.deployment, len(a.keys))
}

// String covers %v and %s.
func (a Archive) String() string { return a.redacted() }

// GoString covers %#v.
func (a Archive) GoString() string { return a.redacted() }

// Format covers every other verb.
func (a Archive) Format(s fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(s, a.redacted())
}

// MarshalJSON renders the redaction.
func (a Archive) MarshalJSON() ([]byte, error) { return json.Marshal(a.redacted()) }

// LogValue is the slog-safe rendering.
func (a Archive) LogValue() slog.Value { return slog.StringValue(a.redacted()) }

// Want is a key an archive is to carry: its id, the fingerprint the ledger recorded
// for it, which every key file is held to and none goes without, and whether an
// archive without it is refused. A key the ledger has retired
// wraps nothing by the ledger's own proof, so a lost one is noted, never a reason to
// leave the keys that still wrap data keys unarchived.
type Want struct {
	ID          string
	Fingerprint string
	Required    bool
}

// ArchiveName is the directory name for an archive of exactly this key set: two
// archives of the same keys share it, so a backup that finds it already written has
// nothing new to write.
func ArchiveName(keys []ArchiveKey) string {
	sorted := slices.Clone(keys)
	slices.SortFunc(sorted, func(a, b ArchiveKey) int { return strings.Compare(a.ID, b.ID) })

	h := sha256.New()
	for _, k := range sorted {
		fmt.Fprintf(h, "%s %s %d %s\n", k.ID, k.SHA256, k.Size, k.Fingerprint)
	}

	return "sealing-keys-" + hex.EncodeToString(h.Sum(nil))[:16]
}

// Collect reads every key want names from dir, or its retired keys, held to the
// deployment and to the fingerprint the ledger recorded, and answers the files, their
// archive entries and the ids of keys that are not required and no file holds. A
// required key no file holds, or any key whose file does not hold the recorded key,
// refuses the whole set.
func Collect(dir, deployment string, want []Want) (KeyFiles, []ArchiveKey, []string, error) {
	files := map[string][]byte{}

	var (
		entries []ArchiveKey
		missing []string
	)

	for _, w := range want {
		if _, seen := files[w.ID]; seen {
			continue
		}

		if !IsFingerprint(w.Fingerprint) {
			return KeyFiles{}, nil, nil, fmt.Errorf("%w: the ledger records no fingerprint for key %s, so no file is "+
				"held to one", ErrKeyMismatch, w.ID)
		}

		k, body, err := readFile(dir, deployment, w.ID)

		switch {
		case errors.Is(err, ErrKeyAbsent) && !w.Required:
			missing = append(missing, w.ID)

			continue
		case err != nil:
			return KeyFiles{}, nil, nil, err
		}

		fp := Fingerprint(deployment, w.ID, k)
		if !hmac.Equal([]byte(fp), []byte(w.Fingerprint)) {
			return KeyFiles{}, nil, nil, fmt.Errorf("%w: key %s", ErrKeyMismatch, w.ID)
		}

		sum := sha256.Sum256(body)
		files[w.ID] = body
		entries = append(entries, ArchiveKey{ID: w.ID, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body)),
			Fingerprint: fp})
	}

	slices.SortFunc(entries, func(a, b ArchiveKey) int { return strings.Compare(a.ID, b.ID) })

	return newKeyFiles(files), entries, missing, nil
}

// ErrNothingHeld is an archive of keys none of which is held here.
var ErrNothingHeld = errors.New("sealing: no key to archive is held here")

// WriteArchive writes the keys want names, read from dir, into an archive named for
// the set under parent, which it creates 0700, and answers its path, whether this
// call wrote it, and the keys it left out as missing (Collect). An archive of the same
// set already there is verified and answered unchanged; anything else at that name is
// refused.
//
// WRITTEN UNDER A STAGING NAME AND PUBLISHED BY A RENAME, the manifest last: a crash
// leaves a staging directory no reader takes for an archive, never a half-written one
// under the name a later backup of the same keys must use.
func WriteArchive(inst durablefile.Installer, dir, deployment string, want []Want, parent string, now time.Time) (
	string, bool, []string, error,
) {
	files, entries, missing, err := Collect(dir, deployment, want)
	if err != nil {
		return "", false, nil, err
	}

	if len(entries) == 0 {
		return "", false, missing, ErrNothingHeld
	}

	// THE MANIFEST IS RENDERED AND BOUNDED BEFORE ANYTHING IS WRITTEN: one a reader
	// would refuse must not leave a staged copy of every key behind each time.
	manifest, err := renderManifest(deployment, entries, now)
	if err != nil {
		return "", false, missing, err
	}

	if err := EnsureDir(inst, parent); err != nil {
		return "", false, missing, err
	}

	path := filepath.Join(parent, ArchiveName(entries))

	if done, err := existingArchive(inst, parent, path, deployment, entries); done || err != nil {
		return path, false, missing, err
	}

	staging, err := os.MkdirTemp(parent, stagingPrefix+filepath.Base(path)+"-")
	if err != nil {
		return "", false, missing, fmt.Errorf("sealing: stage %s: %w", path, err)
	}

	if err := writeArchiveFiles(inst, staging, entries, files, manifest); err != nil {
		return "", false, missing, err
	}

	rename := inst.Rename
	if rename == nil {
		rename = os.Rename
	}

	if err := rename(staging, path); err != nil {
		// ANOTHER WRITER PUBLISHED THE SAME SET FIRST: what it published is verified,
		// and the staging copy is left, as nothing here deletes a key file.
		if done, verr := existingArchive(inst, parent, path, deployment, entries); done || verr != nil {
			return path, false, missing, verr
		}

		return "", false, missing, fmt.Errorf("sealing: publish %s: %w", path, err)
	}

	if err := inst.SyncDirectory(parent); err != nil {
		return path, false, missing, fmt.Errorf("sealing: commit %s: %w", path, err)
	}

	return path, true, missing, nil
}

// existingArchive verifies an archive already at path as one of exactly these keys,
// a directory and never a link to one, and commits parent so a reuse is as durable as
// a write; false with no error is nothing there.
func existingArchive(inst durablefile.Installer, parent, path, deployment string, entries []ArchiveKey) (bool,
	error,
) {
	info, err := os.Lstat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return true, fmt.Errorf("sealing: examine %s: %w", path, err)
	case !info.IsDir():
		return true, fmt.Errorf("sealing: %s is already there and is not a directory (a link is not an archive)",
			path)
	}

	a, err := ReadArchive(path, deployment)
	if err != nil {
		return true, fmt.Errorf("sealing: %s is already there and is not a whole archive of these keys "+
			"(remove it after checking it holds nothing else, and run this again): %w", path, err)
	}

	if !slices.Equal(a.keys, entries) {
		return true, fmt.Errorf("sealing: %s is already there and holds other keys", path)
	}

	if err := inst.SyncDirectory(parent); err != nil {
		return true, fmt.Errorf("sealing: commit %s: %w", path, err)
	}

	return true, nil
}

// renderManifest is an archive's manifest, refused when a reader would refuse it.
func renderManifest(deployment string, entries []ArchiveKey, now time.Time) ([]byte, error) {
	manifest, err := json.MarshalIndent(ArchiveManifest{
		Kind: ArchiveKind, Schema: archiveSchema, Deployment: deployment, CreatedAt: now.UTC(), Keys: entries,
	}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("sealing: render the manifest: %w", err)
	}

	manifest = append(manifest, '\n')

	if len(manifest) > maxArchiveManifest {
		return nil, fmt.Errorf("sealing: a manifest of %d keys is %d bytes, past the %d a reader reads",
			len(entries), len(manifest), maxArchiveManifest)
	}

	return manifest, nil
}

func writeArchiveFiles(inst durablefile.Installer, dir string, entries []ArchiveKey, files KeyFiles,
	manifest []byte,
) error {
	for _, e := range entries {
		body := files.body(e.ID)

		if _, err := inst.InstallNew(dir, FileName(e.ID), fileMode, func(w io.Writer) error {
			_, werr := w.Write(body)

			return werr
		}); err != nil {
			return fmt.Errorf("sealing: write key %s into %s: %w", e.ID, dir, err)
		}
	}

	if _, err := inst.InstallNew(dir, ArchiveManifestName, fileMode, func(w io.Writer) error {
		_, werr := w.Write(manifest)

		return werr
	}); err != nil {
		return fmt.Errorf("sealing: write %s's manifest: %w", dir, err)
	}

	return nil
}

// ReadArchive reads and verifies a key archive for deployment: its manifest, read
// strictly, and every key file it names against the manifest's digest, size and
// fingerprint and against the deployment. Nothing beyond the manifest's names is
// read, and nothing of a key is quoted.
func ReadArchive(src, deployment string) (Archive, error) {
	body, err := regularfile.ReadFile(filepath.Join(src, ArchiveManifestName), maxArchiveManifest,
		regularfile.Options{NoFollow: true})
	if err != nil {
		return Archive{}, fmt.Errorf("sealing: read %s's manifest: %w", src, err)
	}

	m, err := decodeManifest(body)
	if err != nil {
		return Archive{}, fmt.Errorf("sealing: %s: %w", src, err)
	}

	switch {
	case m.Kind != ArchiveKind:
		return Archive{}, fmt.Errorf("sealing: %s is not a key archive", src)
	case m.Schema != archiveSchema:
		return Archive{}, fmt.Errorf("sealing: %s is a key archive of schema %d, and this billet reads schema %d",
			src, m.Schema, archiveSchema)
	case CheckID(m.Deployment) != nil:
		return Archive{}, fmt.Errorf("sealing: %s's manifest names no deployment billet can read", src)
	case m.Deployment != deployment:
		return Archive{}, fmt.Errorf("%w: %s holds deployment %s's keys, and this is %s", ErrNotThisDeployment, src,
			m.Deployment, deployment)
	case len(m.Keys) == 0:
		return Archive{}, fmt.Errorf("sealing: %s names no key", src)
	}

	files := make(map[string][]byte, len(m.Keys))

	for _, k := range m.Keys {
		if CheckID(k.ID) != nil || files[k.ID] != nil {
			return Archive{}, fmt.Errorf("sealing: %s names a key that is no key's id, or one twice", src)
		}

		body, err := readArchiveMember(src, deployment, k)
		if err != nil {
			return Archive{}, err
		}

		files[k.ID] = body
	}

	shown := m
	shown.Keys = slices.Clone(m.Keys)

	return Archive{Path: src, Manifest: shown, deployment: m.Deployment, keys: slices.Clone(m.Keys),
		files: newKeyFiles(files)}, nil
}

func readArchiveMember(src, deployment string, k ArchiveKey) ([]byte, error) {
	path := filepath.Join(src, FileName(k.ID))

	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return nil, fmt.Errorf("sealing: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("sealing: %s is mode %o; a key file is its owner's alone (0600)", path,
			info.Mode().Perm())
	}

	body, err := regularfile.ReadAllLimited(f, path, maxKeyFile)
	if err != nil {
		return nil, fmt.Errorf("sealing: read %s: %w", path, err)
	}

	sum := sha256.Sum256(body)
	if int64(len(body)) != k.Size || hex.EncodeToString(sum[:]) != k.SHA256 {
		return nil, fmt.Errorf("sealing: %s is not the file the manifest names", path)
	}

	key, err := Decode(body, deployment, k.ID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	if !hmac.Equal([]byte(Fingerprint(deployment, k.ID, key)), []byte(k.Fingerprint)) {
		return nil, fmt.Errorf("%w: %s is not the key the manifest names", ErrKeyMismatch, path)
	}

	return body, nil
}

// decodeManifest reads one manifest strictly: no member billet does not write, none
// written twice, and nothing after the one document. Nothing of the body is quoted.
func decodeManifest(body []byte) (ArchiveManifest, error) {
	refused := errors.New("the manifest is not a key archive's")

	if repeatsMember(body) || !exactMembers(body) {
		return ArchiveManifest{}, refused
	}

	var m ArchiveManifest

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&m); err != nil {
		return ArchiveManifest{}, refused
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return ArchiveManifest{}, refused
	}

	return m, nil
}

// manifestMembers and keyMembers are the members a manifest and each of its keys
// carry, every one of them, spelt exactly: encoding/json matches a member's name to a
// field ignoring case, so "Kind" would otherwise stand for "kind".
var (
	manifestMembers = []string{"created_at", "deployment", "keys", "kind", "schema"}
	keyMembers      = []string{"fingerprint", "id", "sha256", "size"}
)

// exactMembers reports whether body's object and each of its keys has exactly the
// members billet writes, none null.
func exactMembers(body []byte) bool {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil || !hasExactly(top, manifestMembers) {
		return false
	}

	var keys []map[string]json.RawMessage
	if json.Unmarshal(top["keys"], &keys) != nil {
		return false
	}

	for _, k := range keys {
		if !hasExactly(k, keyMembers) {
			return false
		}
	}

	return true
}

func hasExactly(object map[string]json.RawMessage, names []string) bool {
	if len(object) != len(names) {
		return false
	}

	for _, name := range names {
		v, ok := object[name]
		if !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return false
		}
	}

	return true
}

// repeatsMember reports whether any object in body names a member twice, or body is
// not JSON at all: encoding/json keeps the last of two values and says nothing.
func repeatsMember(body []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(body))

	type frame struct {
		object bool
		key    bool
		seen   map[string]bool
	}

	var stack []frame

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return false
		}

		if err != nil {
			return true
		}

		top := len(stack) - 1

		// A MEMBER'S NAME: an object expecting a key reads a string.
		if top >= 0 && stack[top].object && stack[top].key {
			name, ok := tok.(string)
			if !ok {
				if d, isDelim := tok.(json.Delim); isDelim && d == '}' {
					stack = stack[:top]

					continue
				}

				return true
			}

			if stack[top].seen[name] {
				return true
			}

			stack[top].seen[name] = true
			stack[top].key = false

			continue
		}

		switch tok {
		case json.Delim('{'):
			stack = append(stack, frame{object: true, key: true, seen: map[string]bool{}})

			continue
		case json.Delim('['):
			stack = append(stack, frame{})

			continue
		case json.Delim('}'), json.Delim(']'):
			stack = stack[:top]
		}

		// A VALUE FINISHED: the enclosing object expects its next key.
		if len(stack) > 0 && stack[len(stack)-1].object {
			stack[len(stack)-1].key = true
		}
	}
}

// ImportResult is what an import did with each key.
type ImportResult struct {
	// Installed are the keys written into the key directory or its retired keys,
	// those published before a failure included.
	Installed []string
	// Already are the keys the directory, or its retired keys, already held, byte
	// for byte.
	Already []string
	// Unrecorded are the archive's keys the destination's ledger names nothing of,
	// which are left out: a key is installed only to be held to what a ledger recorded.
	Unrecorded []string
}

// Touched is every key the import installed or found already here, which a
// privileged caller hands back to the service account.
func (r ImportResult) Touched() []string { return slices.Concat(r.Installed, r.Already) }

// LedgerKey is what the destination's ledger recorded of a key: its fingerprint, and
// whether it is retired, which places its file among the retired keys.
type LedgerKey struct {
	Fingerprint string
	Retired     bool
}

// Import installs every key of a verified archive that dir does not hold. ledger is
// what the destination's ledger recorded of each key it names, and nil, a ledger that
// could not be asked, refuses the import: a key is installed only to be held to what a
// ledger recorded. A key whose file is not the key the ledger fingerprinted refuses the
// import, a key the ledger retired is installed among the retired keys, and a key it
// names nothing of is left out and answered as unrecorded. Every key
// is judged before any is written: a key dir already holds with other bytes, or
// cannot read, refuses the whole import, because billet never writes over a key and
// never reads a key it cannot read as absent. The caller holds the identity
// directory's exclusion; what was published before a failure is answered with it.
func Import(inst durablefile.Installer, dir, deployment string, a Archive, ledger map[string]LedgerKey) (
	ImportResult, error,
) {
	if a.deployment != deployment || len(a.keys) == 0 {
		return ImportResult{}, fmt.Errorf("%w: the archive is not one read for this deployment", ErrNotThisDeployment)
	}

	if ledger == nil {
		return ImportResult{}, errors.New("sealing: no ledger's record of its keys was given, so no key is imported")
	}

	var (
		out     ImportResult
		install []string
	)

	for _, k := range a.keys {
		body := a.files.body(k.ID)

		// THE BYTES ARE HELD TO THE LEDGER, not the manifest's word for them.
		key, err := Decode(body, deployment, k.ID)
		if err != nil {
			return ImportResult{}, fmt.Errorf("sealing: the archive's key %s: %w", k.ID, err)
		}

		want, named := ledger[k.ID]
		if named && !hmac.Equal([]byte(want.Fingerprint), []byte(Fingerprint(deployment, k.ID, key))) {
			return ImportResult{}, fmt.Errorf("%w: the archive's key %s is not the key this ledger names; "+
				"nothing is imported", ErrKeyMismatch, k.ID)
		}

		if !named {
			out.Unrecorded = append(out.Unrecorded, k.ID)

			continue
		}

		_, held, err := readFile(dir, deployment, k.ID)

		switch {
		case errors.Is(err, ErrKeyAbsent):
			install = append(install, k.ID)
		case err != nil:
			return ImportResult{}, fmt.Errorf("sealing: key %s is here and could not be read, so nothing is "+
				"imported: %w", k.ID, err)
		case !bytes.Equal(held, body):
			// ANOTHER FILE UNDER A KEY THE LEDGER NAMES is a mismatch, said as one.
			return ImportResult{}, fmt.Errorf("%w: key %s is here already with other bytes; nothing is imported, "+
				"and neither is replaced", ErrKeyMismatch, k.ID)
		default:
			out.Already = append(out.Already, k.ID)
		}
	}

	// A KEY FOUND ALREADY HERE MAY BE ONE AN EARLIER IMPORT PUBLISHED AND NEVER
	// COMMITTED (its directory's sync failed): its directory is committed now, before
	// the import answers it held.
	if len(out.Already) > 0 {
		for _, d := range []string{dir, filepath.Join(dir, RetiredName)} {
			if present, err := realDir(d); err != nil {
				return out, err
			} else if present {
				if err := inst.SyncDirectory(d); err != nil {
					return out, fmt.Errorf("sealing: commit %s: %w", d, err)
				}
			}
		}
	}

	for _, id := range install {
		into := dir
		if ledger[id].Retired {
			into = filepath.Join(dir, RetiredName)
		}

		if err := EnsureDir(inst, dir); err != nil {
			return out, err
		}

		if err := EnsureDir(inst, into); err != nil {
			return out, err
		}

		body := a.files.body(id)

		if _, err := inst.InstallNew(into, FileName(id), fileMode, func(w io.Writer) error {
			_, werr := w.Write(body)

			return werr
		}); err != nil {
			// PUBLISHED AND THEN FAILED (a staging name left, a directory not
			// committed): the file is there and is handed back with the rest.
			if Published(into, id, body) {
				out.Installed = append(out.Installed, id)
			}

			return out, fmt.Errorf("sealing: install key %s: %w", id, err)
		}

		out.Installed = append(out.Installed, id)
	}

	return out, nil
}

// Published reports whether dir holds a regular file under id's name with exactly
// body: an install that failed after it published its file.
func Published(dir, id string, body []byte) bool {
	got, err := regularfile.ReadFile(filepath.Join(dir, FileName(id)), maxKeyFile, regularfile.Options{NoFollow: true})

	return err == nil && bytes.Equal(got, body)
}
