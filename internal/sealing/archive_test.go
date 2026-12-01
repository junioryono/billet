package sealing_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/sealing"
)

// twoKeys is a key directory holding two keys, one of them retired, and the wants an
// archive of both names, each with its fingerprint.
func twoKeys(t *testing.T) (string, []string, []sealing.Want) {
	t.Helper()

	dir, first, firstKey := installed(t)
	second, k := newKey(t)

	if err := sealing.Install(durablefile.Installer{}, dir, deployment, second, k); err != nil {
		t.Fatalf("install: %v", err)
	}

	if err := sealing.Retire(durablefile.Installer{}, dir, deployment, first,
		sealing.Fingerprint(deployment, first, firstKey)); err != nil {
		t.Fatalf("retire: %v", err)
	}

	return dir, []string{first, second}, []sealing.Want{
		{ID: first, Fingerprint: sealing.Fingerprint(deployment, first, firstKey)},
		{ID: second, Fingerprint: sealing.Fingerprint(deployment, second, k), Required: true},
	}
}

func writeArchive(t *testing.T, dir string, want []sealing.Want) (string, string) {
	t.Helper()

	parent := filepath.Join(t.TempDir(), "backups")

	path, written, missing, err := sealing.WriteArchive(durablefile.Installer{}, dir, deployment, want, parent,
		time.Now())
	if err != nil || !written || len(missing) != 0 {
		t.Fatalf("WriteArchive = %s, written %v, missing %v, %v", path, written, missing, err)
	}

	return path, parent
}

func TestAKeyArchiveCarriesEveryKeyAndIsReadBack(t *testing.T) {
	t.Parallel()

	dir, _, want := twoKeys(t)
	path, parent := writeArchive(t, dir, want)

	a, err := sealing.ReadArchive(path, deployment)
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}

	if len(a.Manifest.Keys) != 2 || a.Manifest.Deployment != deployment {
		t.Errorf("the archive holds %+v", a.Manifest)
	}

	for _, k := range a.Manifest.Keys {
		if !slices.ContainsFunc(want, func(w sealing.Want) bool {
			return w.ID == k.ID && w.Fingerprint == k.Fingerprint
		}) {
			t.Errorf("the archive's key %s carries fingerprint %s, not the one asked for", k.ID, k.Fingerprint)
		}
	}

	for _, name := range []string{"", sealing.ArchiveManifestName} {
		info, err := os.Stat(filepath.Join(path, name))
		if err != nil {
			t.Fatalf("stat: %v", err)
		}

		if info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is mode %o; an archive of keys is its owner's alone", filepath.Join(path, name),
				info.Mode().Perm())
		}
	}

	// THE SAME SET AGAIN IS THE SAME ARCHIVE, verified and not written twice.
	again, written, _, err := sealing.WriteArchive(durablefile.Installer{}, dir, deployment, want, parent, time.Now())
	if err != nil || written || again != path {
		t.Errorf("a second archive of the same keys: %s, written %v, %v", again, written, err)
	}

	// AND NOTHING BUT THE ARCHIVE IS LEFT BESIDE IT: its staging name is gone.
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 1 {
		t.Errorf("the archive's parent holds %d entries: %v", len(entries), err)
	}
}

// AN ARCHIVE ALREADY AT A SET'S NAME IS VERIFIED, never taken on its name: a damaged
// one refuses the backup rather than standing for the keys.
func TestAnArchiveAlreadyThereIsVerifiedNotTrusted(t *testing.T) {
	t.Parallel()

	dir, ids, want := twoKeys(t)
	path, parent := writeArchive(t, dir, want)

	if err := os.Remove(filepath.Join(path, sealing.FileName(ids[1]))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if _, written, _, err := sealing.WriteArchive(durablefile.Installer{}, dir, deployment, want, parent,
		time.Now()); err == nil || written || !strings.Contains(err.Error(), "is not a whole archive") {
		t.Errorf("a damaged archive at the set's name was accepted: written %v, %v", written, err)
	}

	// NOR IS A LINK AT THE NAME, to a whole archive though it is: a copy that keeps
	// links carries no key.
	linked := filepath.Join(t.TempDir(), "backups")
	if err := os.Mkdir(linked, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	whole, _ := writeArchive(t, dir, want)
	if err := os.Symlink(whole, filepath.Join(linked, filepath.Base(whole))); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if _, written, _, err := sealing.WriteArchive(durablefile.Installer{}, dir, deployment, want, linked,
		time.Now()); err == nil || written || !strings.Contains(err.Error(), "is not a directory") {
		t.Errorf("a link at the set's name: written %v, %v, want it refused", written, err)
	}

	// NOR AN ARCHIVE OF OTHER KEYS UNDER THE NAME.
	other, _, otherWant := twoKeys(t)
	otherPath, _ := writeArchive(t, other, otherWant)
	impostor := filepath.Join(t.TempDir(), "backups")

	if err := os.Mkdir(impostor, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.Rename(otherPath, filepath.Join(impostor, filepath.Base(path))); err != nil {
		t.Fatalf("rename: %v", err)
	}

	if _, written, _, err := sealing.WriteArchive(durablefile.Installer{}, dir, deployment, want, impostor,
		time.Now()); err == nil || written || !strings.Contains(err.Error(), "holds other keys") {
		t.Errorf("another key set under the set's name: written %v, %v, want it refused", written, err)
	}
}

// A WRITE INTERRUPTED BEFORE ITS PUBLICATION LEAVES NOTHING UNDER THE SET'S NAME, and
// the next write of the same keys publishes a whole archive beside what it left.
func TestAnInterruptedArchiveBlocksNothing(t *testing.T) {
	t.Parallel()

	dir, _, want := twoKeys(t)
	parent := filepath.Join(t.TempDir(), "backups")

	down := errors.New("the host went down")
	interrupted := durablefile.Installer{Rename: func(string, string) error { return down }}

	// INTERRUPTED AT THE PUBLICATION ITSELF, every member already written.
	if _, written, _, err := sealing.WriteArchive(interrupted, dir, deployment, want, parent,
		time.Now()); !errors.Is(err, down) || written {
		t.Fatalf("an interrupted archive: written %v, %v; want the interruption at its publication", written, err)
	}

	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".staging-") {
		t.Fatalf("an interrupted archive left %v, %v; want one staging directory and nothing at the set's name",
			entries, err)
	}

	path, written, _, err := sealing.WriteArchive(durablefile.Installer{}, dir, deployment, want, parent,
		time.Now())
	if err != nil || !written {
		t.Fatalf("the archive after an interrupted one: written %v, %v", written, err)
	}

	if _, err := sealing.ReadArchive(path, deployment); err != nil {
		t.Errorf("the archive after an interrupted one does not read back: %v", err)
	}
}

// A RETIRED KEY NO FILE HOLDS IS LEFT OUT AND NAMED; a key values wait on is never
// left out.
func TestALostRetiredKeyIsNotedAndALostCurrentKeyRefuses(t *testing.T) {
	t.Parallel()

	dir, ids, want := twoKeys(t)

	if err := os.Remove(filepath.Join(dir, sealing.RetiredName, sealing.FileName(ids[0]))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	path, written, missing, err := sealing.WriteArchive(durablefile.Installer{}, dir, deployment, want,
		filepath.Join(t.TempDir(), "backups"), time.Now())
	if err != nil || !written || !slices.Equal(missing, []string{ids[0]}) {
		t.Fatalf("an archive missing a retired key: %s, written %v, missing %v, %v", path, written, missing, err)
	}

	if err := os.Remove(filepath.Join(dir, sealing.FileName(ids[1]))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	parent := filepath.Join(t.TempDir(), "backups")
	if _, _, _, err := sealing.WriteArchive(durablefile.Installer{}, dir, deployment, want, parent,
		time.Now()); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Errorf("an archive missing a required key: %v, want ErrKeyAbsent", err)
	}

	// REFUSED BEFORE ANYTHING IS CREATED, its parent included.
	if _, err := os.Lstat(parent); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused archive created %s: %v", parent, err)
	}
}

// A KEY WHOSE FILE IS NOT THE KEY THE LEDGER RECORDED IS NEVER ARCHIVED.
func TestAKeyTheLedgerRecordedDifferentlyIsNotArchived(t *testing.T) {
	t.Parallel()

	dir, _, want := twoKeys(t)

	// A FINGERPRINT THE LEDGER NEVER RECORDED is no opt-out from the check.
	unrecorded := slices.Clone(want)
	unrecorded[1].Fingerprint = ""

	if _, _, _, err := sealing.WriteArchive(durablefile.Installer{}, dir, deployment, unrecorded,
		filepath.Join(t.TempDir(), "backups"), time.Now()); !errors.Is(err, sealing.ErrKeyMismatch) ||
		!strings.Contains(err.Error(), "records no fingerprint") {
		t.Errorf("an archive of a key with no recorded fingerprint: %v, want ErrKeyMismatch", err)
	}

	want[1].Fingerprint = strings.Repeat("e", 64)

	if _, _, _, err := sealing.WriteArchive(durablefile.Installer{}, dir, deployment, want,
		filepath.Join(t.TempDir(), "backups"), time.Now()); !errors.Is(err, sealing.ErrKeyMismatch) {
		t.Errorf("an archive of a key the ledger recorded differently: %v, want ErrKeyMismatch", err)
	}
}

// manifestKeys is the manifest's key entries, each an object.
func manifestKeys(t *testing.T, m map[string]any) []map[string]any {
	t.Helper()

	list, ok := m["keys"].([]any)
	if !ok {
		t.Fatalf("the manifest's keys are %T", m["keys"])
	}

	out := make([]map[string]any, 0, len(list))

	for _, e := range list {
		entry, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("a manifest key entry is %T", e)
		}

		out = append(out, entry)
	}

	return out
}

// rewriteManifest edits a copy of the archive's manifest as JSON and writes it back.
func rewriteManifest(t *testing.T, path string, edit func(m map[string]any)) {
	t.Helper()

	file := filepath.Join(path, sealing.ArchiveManifestName)

	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	edit(m)

	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	if err := os.WriteFile(file, out, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestAKeyArchiveThatIsNotThisDeploymentsOrIsAlteredIsRefused(t *testing.T) {
	t.Parallel()

	dir, ids, want := twoKeys(t)
	path, _ := writeArchive(t, dir, want)

	if _, err := sealing.ReadArchive(path, "fedcba9876543210fedcba9876543210"); !errors.Is(err,
		sealing.ErrNotThisDeployment) {
		t.Errorf("another deployment's archive: %v, want ErrNotThisDeployment", err)
	}

	// A FINGERPRINT CHANGED ALONE IS REFUSED AS A MISMATCH, by the check that names it.
	fingerprintOnly := copyDir(t, path)
	rewriteManifest(t, fingerprintOnly, func(m map[string]any) {
		keys := manifestKeys(t, m)
		keys[0]["fingerprint"] = strings.Repeat("e", 64)
		m["keys"] = keys
	})

	if _, err := sealing.ReadArchive(fingerprintOnly, deployment); !errors.Is(err, sealing.ErrKeyMismatch) {
		t.Errorf("a manifest whose fingerprint alone changed: %v, want ErrKeyMismatch", err)
	}

	refusals := map[string]func(dup string){
		"a manifest naming another deployment over this one's files": func(dup string) {
			rewriteManifest(t, dup, func(m map[string]any) { m["deployment"] = "fedcba9876543210fedcba9876543210" })
		},
		"another kind": func(dup string) {
			rewriteManifest(t, dup, func(m map[string]any) { m["kind"] = "billet-deployment-backup" })
		},
		"another schema": func(dup string) {
			rewriteManifest(t, dup, func(m map[string]any) { m["schema"] = 2 })
		},
		"no key": func(dup string) {
			rewriteManifest(t, dup, func(m map[string]any) { m["keys"] = []any{} })
		},
		"a key named twice": func(dup string) {
			rewriteManifest(t, dup, func(m map[string]any) {
				keys := manifestKeys(t, m)
				m["keys"] = append(keys, keys[0])
			})
		},
		"a deployment that is no identity": func(dup string) {
			rewriteManifest(t, dup, func(m map[string]any) { m["deployment"] = "<not an id>" })
		},
		"a member billet does not write": func(dup string) {
			rewriteManifest(t, dup, func(m map[string]any) { m["ledger"] = "x" })
		},
		"a member written twice": func(dup string) {
			file := filepath.Join(dup, sealing.ArchiveManifestName)

			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatalf("read: %v", err)
			}

			doubled := strings.Replace(string(b), `"schema"`, `"schema": 1, "schema"`, 1)
			if err := os.WriteFile(file, []byte(doubled), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
		},
		"a second document after the first": func(dup string) {
			file := filepath.Join(dup, sealing.ArchiveManifestName)

			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatalf("read: %v", err)
			}

			if err := os.WriteFile(file, append(b, b...), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
		},
		"a member spelt in another case": func(dup string) {
			rewriteManifest(t, dup, func(m map[string]any) {
				m["Kind"] = m["kind"]
				delete(m, "kind")
			})
		},
		"a member that is null": func(dup string) {
			rewriteManifest(t, dup, func(m map[string]any) { m["created_at"] = nil })
		},
		"a key's member missing": func(dup string) {
			rewriteManifest(t, dup, func(m map[string]any) {
				keys := manifestKeys(t, m)
				delete(keys[0], "size")
				m["keys"] = keys
			})
		},
		"a key's member spelt in another case": func(dup string) {
			rewriteManifest(t, dup, func(m map[string]any) {
				keys := manifestKeys(t, m)
				keys[0]["ID"] = keys[0]["id"]
				delete(keys[0], "id")
				m["keys"] = keys
			})
		},
		"one key's fingerprint, and nothing else, changed": func(dup string) {
			rewriteManifest(t, dup, func(m map[string]any) {
				keys := manifestKeys(t, m)
				keys[0]["fingerprint"] = strings.Repeat("e", 64)
				m["keys"] = keys
			})
		},
		"a missing key file": func(dup string) {
			if err := os.Remove(filepath.Join(dup, sealing.FileName(ids[1]))); err != nil {
				t.Fatalf("remove: %v", err)
			}
		},
		"a key file its group can read": func(dup string) {
			if err := os.Chmod(filepath.Join(dup, sealing.FileName(ids[1])), 0o640); err != nil {
				t.Fatalf("chmod: %v", err)
			}
		},
		"another key under an id": func(dup string) {
			_, k := newKey(t)

			body, err := sealing.Encode(deployment, ids[0], k)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}

			if err := os.WriteFile(filepath.Join(dup, sealing.FileName(ids[0])), body, 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
		},
	}

	for name, alter := range refusals {
		dup := copyDir(t, path)
		alter(dup)

		if _, err := sealing.ReadArchive(dup, deployment); err == nil {
			t.Errorf("%s was read", name)
		} else if strings.Contains(err.Error(), "<not an id>") {
			t.Errorf("%s: the refusal quoted what the manifest said: %v", name, err)
		}
	}

	// ANOTHER DEPLOYMENT'S KEY FILE, with its digest and size and fingerprint written
	// into this deployment's manifest: the file itself is refused.
	foreignDir := sealing.Dir(t.TempDir())

	_, k := newKey(t)
	foreignDeployment := "fedcba9876543210fedcba9876543210"

	if err := sealing.Install(durablefile.Installer{}, foreignDir, foreignDeployment, ids[1], k); err != nil {
		t.Fatalf("install: %v", err)
	}

	foreign := copyDir(t, path)

	body, err := os.ReadFile(filepath.Join(foreignDir, sealing.FileName(ids[1])))
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if err := os.WriteFile(filepath.Join(foreign, sealing.FileName(ids[1])), body, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	sum := sha256Hex(body)

	rewriteManifest(t, foreign, func(m map[string]any) {
		keys := manifestKeys(t, m)
		for _, entry := range keys {
			if entry["id"] == ids[1] {
				entry["sha256"], entry["size"] = sum, len(body)
				entry["fingerprint"] = sealing.Fingerprint(foreignDeployment, ids[1], k)
			}
		}

		m["keys"] = keys
	})

	if _, err := sealing.ReadArchive(foreign, deployment); !errors.Is(err, sealing.ErrNotThisDeployment) {
		t.Errorf("another deployment's key file in this one's archive: %v, want ErrNotThisDeployment", err)
	}
}

func TestAnImportInstallsWhatIsMissingAndNeverReplacesAKey(t *testing.T) {
	t.Parallel()

	dir, ids, want := twoKeys(t)
	path, _ := writeArchive(t, dir, want)

	a, err := sealing.ReadArchive(path, deployment)
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}

	standby := sealing.Dir(t.TempDir())

	got, err := sealing.Import(durablefile.Installer{}, standby, deployment, a, named(want))
	if err != nil || len(got.Installed) != 2 || len(got.Already) != 0 {
		t.Fatalf("the first import: %+v, %v", got, err)
	}

	for _, id := range ids {
		if _, err := sealing.Read(standby, deployment, id); err != nil {
			t.Errorf("key %s does not read back on the standby: %v", id, err)
		}
	}

	again, err := sealing.Import(durablefile.Installer{}, standby, deployment, a, named(want))
	if err != nil || len(again.Installed) != 0 || !slices.Equal(again.Already, slices.Sorted(slices.Values(ids))) {
		t.Errorf("a second import: %+v, %v", again, err)
	}

	// ANOTHER KEY UNDER THE ID THAT SORTS LAST refuses the import before anything is
	// written, the conflicting file left as it was.
	sorted := slices.Sorted(slices.Values(ids))
	conflicted := sealing.Dir(t.TempDir())
	_, k := newKey(t)

	if err := sealing.Install(durablefile.Installer{}, conflicted, deployment, sorted[1], k); err != nil {
		t.Fatalf("install: %v", err)
	}

	before, err := os.ReadFile(filepath.Join(conflicted, sealing.FileName(sorted[1])))
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if _, err := sealing.Import(durablefile.Installer{}, conflicted, deployment, a, named(want)); err == nil ||
		!strings.Contains(err.Error(), "with other bytes") || !errors.Is(err, sealing.ErrKeyMismatch) {
		t.Fatalf("an import over another key of the same id: %v, want it refused as other bytes", err)
	}

	// A KEY HERE THAT CANNOT BE READ refuses the import too, never read as absent.
	unreadable := sealing.Dir(t.TempDir())
	if err := sealing.Install(durablefile.Installer{}, unreadable, deployment, sorted[1], k); err != nil {
		t.Fatalf("install: %v", err)
	}

	if err := os.Chmod(filepath.Join(unreadable, sealing.FileName(sorted[1])), 0o640); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	if _, err := sealing.Import(durablefile.Installer{}, unreadable, deployment, a, named(want)); err == nil ||
		!strings.Contains(err.Error(), "could not be read") {
		t.Errorf("an import beside a key file that cannot be read: %v, want it refused", err)
	}

	// A KEY THE LEDGER NAMES, HERE WITH OTHER BYTES, IS A MISMATCH, said as one.
	// The ledger names the ARCHIVE's key, so the archive passes the ledger's check and
	// the file already here, holding another, is what refuses.
	archived := map[string]string{}
	for _, w := range want {
		archived[w.ID] = w.Fingerprint
	}

	namedOne := map[string]sealing.LedgerKey{sorted[1]: {Fingerprint: archived[sorted[1]]}}
	if _, err := sealing.Import(durablefile.Installer{}, conflicted, deployment, a, namedOne); !errors.Is(err,
		sealing.ErrKeyMismatch) {
		t.Errorf("another file under a key the ledger names: %v, want ErrKeyMismatch", err)
	}

	// AND AN ARCHIVE READ FOR ANOTHER DEPLOYMENT IS NOT IMPORTED INTO THIS ONE.
	if _, err := sealing.Import(durablefile.Installer{}, sealing.Dir(t.TempDir()),
		"fedcba9876543210fedcba9876543210", a, named(want)); !errors.Is(err, sealing.ErrNotThisDeployment) ||
		!strings.Contains(err.Error(), "not one read for this deployment") {
		t.Errorf("an archive imported into another deployment: %v, want ErrNotThisDeployment", err)
	}

	if _, err := sealing.Read(conflicted, deployment, sorted[0]); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Errorf("a refused import wrote key %s anyway: %v", sorted[0], err)
	}

	after, err := os.ReadFile(filepath.Join(conflicted, sealing.FileName(sorted[1])))
	if err != nil || !bytes.Equal(after, before) {
		t.Errorf("the refused import changed the key already there (%v)", err)
	}
}

// AN ARCHIVED KEY THE DESTINATION'S LEDGER RECORDED DIFFERENTLY REFUSES THE IMPORT.
func TestAnImportOfAKeyTheLedgerRecordedDifferentlyRefuses(t *testing.T) {
	t.Parallel()

	dir, ids, want := twoKeys(t)
	path, _ := writeArchive(t, dir, want)

	a, err := sealing.ReadArchive(path, deployment)
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}

	standby := sealing.Dir(t.TempDir())

	if _, err := sealing.Import(durablefile.Installer{}, standby, deployment, a,
		map[string]sealing.LedgerKey{ids[1]: {Fingerprint: strings.Repeat("e", 64)}}); !errors.Is(err,
		sealing.ErrKeyMismatch) {
		t.Errorf("an archived key the ledger recorded differently: %v, want ErrKeyMismatch", err)
	}

	if current, retired, err := sealing.Present(standby); err != nil || len(current)+len(retired) != 0 {
		t.Errorf("the refused import wrote %v %v (%v)", current, retired, err)
	}

	// A KEY THE LEDGER RETIRED IS INSTALLED AMONG THE RETIRED KEYS, and one it holds
	// current in the key directory.
	ledger := map[string]sealing.LedgerKey{
		ids[0]: {Fingerprint: want[0].Fingerprint, Retired: true},
		ids[1]: {Fingerprint: want[1].Fingerprint},
	}

	if _, err := sealing.Import(durablefile.Installer{}, standby, deployment, a, ledger); err != nil {
		t.Fatalf("an import the ledger recorded: %v", err)
	}

	current, retired, err := sealing.Present(standby)
	if err != nil || !slices.Equal(current, []string{ids[1]}) || !slices.Equal(retired, []string{ids[0]}) {
		t.Errorf("an import placed %v current and %v retired (%v); want %s current and %s retired", current, retired,
			err, ids[1], ids[0])
	}

	// A KEY THE LEDGER NAMES NOTHING OF IS LEFT OUT, and said to be: a ledger that
	// names one key of the archive's two, or none, installs that one, or none.
	for name, ledger := range map[string]map[string]sealing.LedgerKey{
		"one":  {ids[1]: {Fingerprint: want[1].Fingerprint}},
		"none": {},
	} {
		dir := sealing.Dir(t.TempDir())

		got, err := sealing.Import(durablefile.Installer{}, dir, deployment, a, ledger)
		if err != nil {
			t.Fatalf("an import into a ledger naming %s: %v", name, err)
		}

		if _, err := sealing.Read(dir, deployment, ids[0]); !errors.Is(err, sealing.ErrKeyAbsent) {
			t.Errorf("a ledger naming %s: the unrecorded key %s was installed (%v)", name, ids[0], err)
		}

		if !slices.Contains(got.Unrecorded, ids[0]) || slices.Contains(got.Installed, ids[0]) {
			t.Errorf("a ledger naming %s: the import answered %+v; want %s unrecorded", name, got, ids[0])
		}
	}
}

func TestAnArchiveRendersNoKey(t *testing.T) {
	t.Parallel()

	dir, ids, want := twoKeys(t)
	path, _ := writeArchive(t, dir, want)

	a, err := sealing.ReadArchive(path, deployment)
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}

	body, err := os.ReadFile(filepath.Join(path, sealing.FileName(ids[1])))
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	hexKey := strings.Split(string(body), "\n")[3]

	marshalled, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var logged bytes.Buffer
	slog.New(slog.NewTextHandler(&logged, nil)).Info("x", "archive", a, "pointer", &a)

	// EVERY FORM A KEY FILE'S BYTES TAKE in a rendering: its text, and the byte slice
	// fmt prints in decimal and in Go syntax.
	decimal := fmt.Sprintf("%v", body)
	forms := []string{hexKey, decimal[1 : len(decimal)-1], fmt.Sprintf("%#v", body)[8:]}

	for verb, rendered := range map[string]string{
		"%v": fmt.Sprintf("[%v]", a), "%+v": fmt.Sprintf("%+v", a), "%#v": fmt.Sprintf("%#v", a),
		"%s": fmt.Sprintf("[%s]", a), "%x": fmt.Sprintf("%x", a), "pointer %+v": fmt.Sprintf("%+v", &a),
		"json": string(marshalled), "slog": logged.String(),
	} {
		for _, form := range forms {
			if strings.Contains(rendered, form) {
				t.Errorf("%s rendered a key file: %s", verb, rendered)
			}
		}

		if !strings.Contains(rendered, "redacted") {
			t.Errorf("%s rendered %q, not the redaction", verb, rendered)
		}
	}

	// A VERB THAT DOES NOT FIT turns every method off, the key files' inside the
	// archive included: a pointer is printed, never a file. (The formats are variables,
	// or vet refuses them.)
	hidden := struct{ a sealing.Archive }{a}

	for _, bad := range []string{"%p", "%w", "%t", "%z"} {
		for name, rendered := range map[string]string{
			"archive": fmt.Sprintf(bad, a), "error": fmt.Errorf(bad, a).Error(),
			"an unexported field": fmt.Sprintf(bad, hidden), "an unexported field, %v": fmt.Sprintf("%v", hidden),
		} {
			for _, form := range forms {
				if strings.Contains(rendered, form) {
					t.Errorf("%s of the %s rendered a key file: %s", bad, name, rendered)
				}
			}
		}
	}
}

func copyDir(t *testing.T, src string) string {
	t.Helper()

	dst := filepath.Join(t.TempDir(), "copy")
	if err := os.Mkdir(dst, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}

	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatalf("read: %v", err)
		}

		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	return dst
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)

	return hex.EncodeToString(sum[:])
}

// AN IMPORT THAT FINDS EVERY KEY ALREADY HERE COMMITS THE DIRECTORIES THAT HOLD THEM
// before it answers them held: an earlier import may have published them and failed
// before its directory's commit.
func TestAnImportOfKeysAlreadyHereCommitsTheirDirectories(t *testing.T) {
	t.Parallel()

	dir, _, want := twoKeys(t)
	path, _ := writeArchive(t, dir, want)

	a, err := sealing.ReadArchive(path, deployment)
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}

	var synced []string

	counting := durablefile.Installer{SyncDir: func(d string) error {
		synced = append(synced, d)

		return nil
	}}

	got, err := sealing.Import(counting, dir, deployment, a, named(want))
	if err != nil || len(got.Installed) != 0 || len(got.Already) != 2 {
		t.Fatalf("an import of keys already here: %+v, %v", got, err)
	}

	for _, d := range []string{dir, filepath.Join(dir, sealing.RetiredName)} {
		if !slices.Contains(synced, d) {
			t.Errorf("the import answered its keys held without committing %s (committed %v)", d, synced)
		}
	}
}

// named is a ledger's record of every key in want, none of them retired.
func named(want []sealing.Want) map[string]sealing.LedgerKey {
	out := make(map[string]sealing.LedgerKey, len(want))
	for _, w := range want {
		out[w.ID] = sealing.LedgerKey{Fingerprint: w.Fingerprint}
	}

	return out
}

// AN IMPORT GIVEN NO LEDGER'S RECORD INSTALLS NOTHING: a ledger that could not be
// asked is never read as one that names every key.
func TestAnImportWithNoLedgersRecordInstallsNothing(t *testing.T) {
	t.Parallel()

	dir, _, want := twoKeys(t)
	path, _ := writeArchive(t, dir, want)

	a, err := sealing.ReadArchive(path, deployment)
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}

	standby := sealing.Dir(t.TempDir())

	if got, err := sealing.Import(durablefile.Installer{}, standby, deployment, a, nil); err == nil ||
		len(got.Installed) != 0 {
		t.Errorf("an import with no ledger's record: %+v, %v; want it refused", got, err)
	}

	if current, retired, err := sealing.Present(standby); err != nil || len(current)+len(retired) != 0 {
		t.Errorf("the refused import wrote %v %v (%v)", current, retired, err)
	}
}
