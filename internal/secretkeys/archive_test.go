package secretkeys_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/secretkeys"
)

// twoKeys is a key directory holding two keys, one of them retired.
func twoKeys(t *testing.T) (dir string, ids []string) {
	t.Helper()

	dir, first, _ := installed(t)
	second, k := newKey(t)

	if err := secretkeys.Install(durablefile.Installer{}, dir, deployment, second, k); err != nil {
		t.Fatalf("install: %v", err)
	}

	if err := secretkeys.Retire(durablefile.Installer{}, dir, first); err != nil {
		t.Fatalf("retire: %v", err)
	}

	return dir, []string{first, second}
}

func TestAKeyArchiveCarriesEveryKeyAndIsReadBack(t *testing.T) {
	t.Parallel()

	dir, ids := twoKeys(t)
	parent := filepath.Join(t.TempDir(), "secret-key-backups")

	path, written, err := secretkeys.WriteArchive(durablefile.Installer{}, dir, deployment, ids, parent, time.Now())
	if err != nil || !written {
		t.Fatalf("WriteArchive = %s, %v, %v", path, written, err)
	}

	m, bodies, err := secretkeys.ReadArchive(path, deployment)
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}

	if len(m.Keys) != 2 || len(bodies) != 2 || m.Deployment != deployment {
		t.Errorf("the archive holds %+v", m)
	}

	for _, name := range []string{"", secretkeys.ArchiveManifestName} {
		info, err := os.Stat(filepath.Join(path, name))
		if err != nil {
			t.Fatalf("stat: %v", err)
		}

		if info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is mode %o; an archive of keys is its owner's alone", filepath.Join(path, name), info.Mode().Perm())
		}
	}

	// THE SAME SET AGAIN IS THE SAME ARCHIVE, verified and not written twice.
	again, written, err := secretkeys.WriteArchive(durablefile.Installer{}, dir, deployment, ids, parent, time.Now())
	if err != nil || written || again != path {
		t.Errorf("a second archive of the same keys: %s, written %v, %v", again, written, err)
	}
}

func TestAKeyArchiveThatIsNotThisDeploymentsOrIsAlteredIsRefused(t *testing.T) {
	t.Parallel()

	dir, ids := twoKeys(t)

	path, _, err := secretkeys.WriteArchive(durablefile.Installer{}, dir, deployment, ids, filepath.Join(t.TempDir(), "backups"), time.Now())
	if err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}

	if _, _, err := secretkeys.ReadArchive(path, "fedcba9876543210fedcba9876543210"); !errors.Is(err,
		secretkeys.ErrNotThisDeployment) {
		t.Errorf("another deployment's archive: %v, want ErrNotThisDeployment", err)
	}

	// A MANIFEST NAMING ANOTHER DEPLOYMENT over this deployment's files is refused by
	// the manifest alone, before the files are asked.
	relabelled := copyDir(t, path)
	relabelledManifest := filepath.Join(relabelled, secretkeys.ArchiveManifestName)

	mb, err := os.ReadFile(relabelledManifest)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if err := os.WriteFile(relabelledManifest, []byte(strings.Replace(string(mb), deployment,
		"fedcba9876543210fedcba9876543210", 1)), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if _, _, err := secretkeys.ReadArchive(relabelled, deployment); !errors.Is(err, secretkeys.ErrNotThisDeployment) {
		t.Errorf("an archive whose manifest names another deployment: %v, want ErrNotThisDeployment", err)
	}

	// A SUBSTITUTED FILE: another key under the first id's name.
	substituted := copyDir(t, path)
	_, k := newKey(t)

	body, err := secretkeys.Encode(deployment, ids[0], k)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	if err := os.WriteFile(filepath.Join(substituted, secretkeys.FileName(ids[0])), body, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if _, _, err := secretkeys.ReadArchive(substituted, deployment); err == nil {
		t.Error("an archive whose key file was replaced was read")
	}

	missing := copyDir(t, path)
	if err := os.Remove(filepath.Join(missing, secretkeys.FileName(ids[1]))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if _, _, err := secretkeys.ReadArchive(missing, deployment); err == nil {
		t.Error("an archive missing a key file was read")
	}

	extra := copyDir(t, path)
	manifest := filepath.Join(extra, secretkeys.ArchiveManifestName)

	b, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if err := os.WriteFile(manifest, []byte(strings.Replace(string(b), `"schema": 1,`,
		`"schema": 1, "ledger": "x",`, 1)), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if _, _, err := secretkeys.ReadArchive(extra, deployment); err == nil {
		t.Error("a manifest with a member billet does not write was read")
	}
}

func TestAnImportInstallsWhatIsMissingAndNeverReplacesAKey(t *testing.T) {
	t.Parallel()

	dir, ids := twoKeys(t)

	path, _, err := secretkeys.WriteArchive(durablefile.Installer{}, dir, deployment, ids, filepath.Join(t.TempDir(), "backups"), time.Now())
	if err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}

	standby := secretkeys.Dir(t.TempDir())

	got, err := secretkeys.Import(durablefile.Installer{}, standby, deployment, path)
	if err != nil || len(got.Installed) != 2 || len(got.Already) != 0 {
		t.Fatalf("the first import: %+v, %v", got, err)
	}

	for _, id := range ids {
		if _, err := secretkeys.Read(standby, deployment, id); err != nil {
			t.Errorf("key %s does not read back on the standby: %v", id, err)
		}
	}

	again, err := secretkeys.Import(durablefile.Installer{}, standby, deployment, path)
	if err != nil || len(again.Installed) != 0 || !slices.Equal(again.Already, slices.Sorted(slices.Values(ids))) {
		t.Errorf("a second import: %+v, %v", again, err)
	}

	// ANOTHER KEY UNDER ONE OF THE IDS refuses the import before anything is written.
	conflicted := secretkeys.Dir(t.TempDir())
	_, k := newKey(t)

	if err := secretkeys.Install(durablefile.Installer{}, conflicted, deployment, ids[1], k); err != nil {
		t.Fatalf("install: %v", err)
	}

	if _, err := secretkeys.Import(durablefile.Installer{}, conflicted, deployment, path); err == nil {
		t.Fatal("an import over another key of the same id was accepted")
	}

	if _, err := secretkeys.Read(conflicted, deployment, ids[0]); !errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("a refused import wrote key %s anyway: %v", ids[0], err)
	}
}

func TestAnArchiveOfAKeyNoFileHoldsIsNotWritten(t *testing.T) {
	t.Parallel()

	dir, ids := twoKeys(t)
	missing, _ := newKey(t)
	parent := filepath.Join(t.TempDir(), "backups")

	if _, _, err := secretkeys.WriteArchive(durablefile.Installer{}, dir, deployment, append(ids, missing), parent,
		time.Now()); !errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("an archive naming a key no file holds: %v, want ErrKeyAbsent", err)
	}

	// REFUSED BEFORE ANYTHING IS CREATED, its parent included.
	if _, err := os.Lstat(parent); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused archive created %s: %v", parent, err)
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
