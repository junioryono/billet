package app

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/state"
)

// A KEY ARCHIVE'S DESTINATION IS JUDGED AS THE FILESYSTEM RESOLVES IT: a second
// spelling of the identity directory is the identity directory, and a link that leads
// nowhere is refused rather than taken for nothing there.
func TestAKeyArchiveDestinationIsJudgedAsTheFilesystemResolvesIt(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	identity := filepath.Join(root, "server")

	if err := os.Mkdir(identity, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := CheckKeyArchiveDestination(filepath.Join(root, "keys"), identity); err != nil {
		t.Fatalf("a destination beside the identity directory: %v", err)
	}

	if err := CheckKeyArchiveDestination(filepath.Join(identity, "keys"), identity); !errors.Is(err,
		ErrKeyArchivePlacement) {
		t.Errorf("a destination inside the identity directory: %v, want ErrKeyArchivePlacement", err)
	}

	// A SECOND SPELLING, where the volume answers to one (macOS's is case-insensitive).
	upper := filepath.Join(root, "SERVER")
	if info, err := os.Stat(upper); err == nil && info.IsDir() {
		if err := CheckKeyArchiveDestination(filepath.Join(upper, "keys"), identity); !errors.Is(err,
			ErrKeyArchivePlacement) {
			t.Errorf("the identity directory spelt another way: %v, want ErrKeyArchivePlacement", err)
		}
	} else {
		t.Log("this volume is case-sensitive, so the identity directory has no second spelling to test")
	}

	dangling := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(root, "not-yet"), dangling); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := CheckKeyArchiveDestination(filepath.Join(dangling, "keys"), identity); !errors.Is(err,
		ErrKeyArchivePlacement) {
		t.Errorf("a destination through a link that leads nowhere: %v, want ErrKeyArchivePlacement", err)
	}
}

// THE ONE LOOK BEYOND THE GUARANTEE REFUSES ONLY WHAT IT IDENTIFIES: a destination
// that directly holds a deployment archive is refused, and an entry the look cannot
// read (a manifest that is a link, not JSON, not readable, or in a directory that
// cannot be searched) is passed over, so a directory once written into as root never
// stops a backup.
func TestThePlacementLookRefusesOnlyWhatItIdentifies(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	archive := filepath.Join(root, "2026-11-30")
	if err := os.Mkdir(archive, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.WriteFile(filepath.Join(archive, "manifest.json"), []byte(`{"kind":"billet-deployment-backup"}`),
		0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := CheckKeyArchiveDestination(root, t.TempDir()); !errors.Is(err, ErrKeyArchivePlacement) {
		t.Errorf("a destination holding a deployment archive: %v, want ErrKeyArchivePlacement", err)
	}

	odd := t.TempDir()

	// What a link leads to is not looked at: one leading to a deployment archive's
	// manifest is passed over like any entry the look does not identify.
	linkedTo := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(linkedTo, []byte(`{"kind":"billet-deployment-backup"}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	for name, write := range map[string]func(manifest string) error{
		"no JSON":          func(m string) error { return os.WriteFile(m, []byte("not json"), 0o600) },
		"a key archive's":  func(m string) error { return os.WriteFile(m, []byte(`{"kind":"`+sealing.ArchiveKind+`"}`), 0o600) },
		"unreadable":       func(m string) error { return os.WriteFile(m, []byte(`{"kind":"billet-deployment-backup"}`), 0o000) },
		"in a closed room": func(m string) error { return os.WriteFile(m, []byte(`{"kind":"billet-deployment-backup"}`), 0o600) },
	} {
		dir := filepath.Join(odd, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}

		if err := write(filepath.Join(dir, "manifest.json")); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	closed := filepath.Join(odd, "in a closed room")
	if err := os.Chmod(closed, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(closed, 0o700); err != nil {
			t.Errorf("restore the directory's mode: %v", err)
		}
	})

	// A process that reads them anyway (root, or one the kernel lets read anything)
	// identifies the unreadable ones and rightly refuses; the case is the one this
	// process cannot read.
	if _, err := os.ReadFile(filepath.Join(odd, "unreadable", "manifest.json")); err == nil {
		return
	}

	if err := CheckKeyArchiveDestination(odd, t.TempDir()); err != nil {
		t.Errorf("a destination beside entries the look cannot read: %v, want them passed over", err)
	}
}

// A LINK WHERE A MANIFEST SHOULD BE IS PASSED OVER, whatever it leads to and whoever
// looks: what it names is not the archive's.
func TestThePlacementLookFollowsNoLink(t *testing.T) {
	t.Parallel()

	linkedTo := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(linkedTo, []byte(`{"kind":"billet-deployment-backup"}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	collection := t.TempDir()

	archive := filepath.Join(collection, "linked")
	if err := os.Mkdir(archive, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.Symlink(linkedTo, filepath.Join(archive, "manifest.json")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := CheckKeyArchiveDestination(collection, t.TempDir()); err != nil {
		t.Errorf("a destination beside a manifest that is a link: %v, want it passed over", err)
	}
}

// A MANIFEST IS BELIEVED BEFORE A NAME: a ledger's archive named like a staged key
// archive is a ledger's archive, and keys are never put inside it.
func TestAManifestIsBelievedBeforeAName(t *testing.T) {
	t.Parallel()

	archive := filepath.Join(t.TempDir(), stagedKeyArchive+"night")
	if err := os.Mkdir(archive, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.WriteFile(filepath.Join(archive, "manifest.json"), []byte(`{"kind":"billet-deployment-backup"}`),
		0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := CheckKeyArchiveDestination(filepath.Join(archive, "keys"), t.TempDir()); !errors.Is(err,
		ErrKeyArchivePlacement) {
		t.Errorf("keys inside a ledger's archive named like a staged key archive: %v, want ErrKeyArchivePlacement", err)
	}
}

// A HAND-BACK NAMES ONE FILE AN ID, the one an import reads first: never a second, other
// file under the same id among the retired keys.
func TestAHandBackNamesOneFileAnID(t *testing.T) {
	t.Parallel()

	identity := t.TempDir()
	id := strings.Repeat("a", 32)

	for _, d := range []string{sealing.Dir(identity), filepath.Join(sealing.Dir(identity), sealing.RetiredName)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}

		if err := os.WriteFile(filepath.Join(d, sealing.FileName(id)), []byte(d), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	if _, files := SealingKeyArtefacts(identity, []string{id}); !slices.Equal(files,
		[]string{filepath.Join(sealing.DirName, sealing.FileName(id))}) {
		t.Errorf("a hand-back named %v; want the current file alone", files)
	}
}

// A RESTORE'S IDENTITY DIRECTORY IS NEVER INSIDE THE KEY ARCHIVE IT BRINGS, nor holds
// it; one beside it is a restore.
func TestARestoreTargetIsHeldApartFromItsKeyArchive(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	keys := filepath.Join(root, "sealing-keys-0123")

	if err := os.Mkdir(keys, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	for name, identity := range map[string]string{
		"inside it":  filepath.Join(keys, "server"),
		"holding it": root,
	} {
		if err := CheckRestoreTarget(identity, keys); !errors.Is(err, ErrKeyArchivePlacement) {
			t.Errorf("an identity directory %s: %v, want ErrKeyArchivePlacement", name, err)
		}
	}

	if err := CheckRestoreTarget(filepath.Join(root, "server"), keys); err != nil {
		t.Errorf("an identity directory beside the key archive: %v", err)
	}
}

// A RING ASKED OF A CONFIG WITH NO CONTROL PLANE HOLDS NO KEY, and does not panic.
func TestARingWithNoControlPlaneHoldsNoKey(t *testing.T) {
	t.Parallel()

	ring := SealingRing(t.Context(), &config.Config{}, "0123456789abcdef0123456789abcdef", nil)

	if _, err := ring.Key(strings.Repeat("a", 32)); err == nil || !strings.Contains(err.Error(), "no server section") {
		t.Errorf("a key with no control plane: %v, want the refusal", err)
	}
}

// A HAND-BACK NAMES ONLY WHAT IS THERE AS BILLET MADE IT: nothing when nothing was
// touched, and never a FIFO where a directory should be, which an open would block on.
func TestAHandBackNamesOnlyWhatBilletMade(t *testing.T) {
	t.Parallel()

	identity := t.TempDir()
	dir := sealing.Dir(identity)

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	id := strings.Repeat("a", 32)
	if err := os.WriteFile(filepath.Join(dir, sealing.FileName(id)), []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := syscall.Mkfifo(filepath.Join(dir, sealing.RetiredName), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	// THE KEY DIRECTORY ALWAYS, the FIFO never, and no file when none was touched.
	if dirs, files := SealingKeyArtefacts(identity, nil); !slices.Equal(dirs, []string{sealing.DirName}) ||
		len(files) != 0 {
		t.Errorf("nothing touched named %v %v; want the key directory alone", dirs, files)
	}

	dirs, files := SealingKeyArtefacts(identity, []string{id, strings.Repeat("b", 32)})
	if !slices.Equal(dirs, []string{sealing.DirName}) ||
		!slices.Equal(files, []string{filepath.Join(sealing.DirName, sealing.FileName(id))}) {
		t.Errorf("named %v and %v; want the key directory and the one key file there", dirs, files)
	}
}

// A PEEKED REGISTRY CARRIES WHERE EACH KEY IS HELD: a key a key-management service
// holds, read back as a local one, would be looked for in a file that never exists.
func TestAPeekedKeyKeepsItsProviderAndReference(t *testing.T) {
	t.Parallel()

	records := []state.SealingKeyRecord{
		{ID: "11111111111111111111111111111111", Provider: "local", Ref: "11111111111111111111111111111111",
			Fingerprint: "ab", State: "previous"},
		{ID: "22222222222222222222222222222222", Provider: "aws-kms", Ref: "arn:aws:kms:eu-west-1:0:key/x",
			State: "current"},
	}

	got := keysOf(records)
	if len(got) != len(records) {
		t.Fatalf("keysOf = %d keys, want %d", len(got), len(records))
	}

	for i, r := range records {
		k := got[i]
		if k.ID != r.ID || string(k.Provider) != r.Provider || k.Ref != r.Ref || k.Fingerprint != r.Fingerprint ||
			string(k.State) != r.State {
			t.Errorf("keysOf[%d] = %+v, want the record %+v", i, k, r)
		}
	}
}

// A NAME THAT BEGINS WITH TWO DOTS IS NOT A PARENT, judged by name where the
// directory does not exist yet: a child called ..keys is inside it, a sibling is not.
func TestATwoDotNameIsInsideItsDirectory(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "absent", "collection")

	if !inside(filepath.Join(dir, "..keys"), dir) {
		t.Errorf("%s/..keys is not inside it", dir)
	}

	if inside(filepath.Join(dir, "..", "..keys"), dir) {
		t.Errorf("a sibling of %s is inside it", dir)
	}

	if !inside(dir, dir) {
		t.Errorf("%s is not inside itself", dir)
	}
}

// A KEY DIRECTORY THAT IS A LINK NAMES NOTHING BENEATH IT for a hand-back, though
// what it leads to holds a real retired keys' directory.
func TestAHandBackNamesNothingThroughALinkedKeyDirectory(t *testing.T) {
	t.Parallel()

	identity := t.TempDir()
	elsewhere := filepath.Join(identity, "elsewhere")

	if err := os.MkdirAll(filepath.Join(elsewhere, sealing.RetiredName), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.Symlink(elsewhere, sealing.Dir(identity)); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if dirs, files := SealingKeyArtefacts(identity, nil); len(dirs)+len(files) != 0 {
		t.Errorf("a linked key directory named %v %v; want nothing", dirs, files)
	}
}

// A RING UNDER THE STORE IDENTITY BACKEND HOLDS NO KEY: a key file left behind under
// the identity directory is never sealed under once the identity lives in a store.
func TestARingUnderTheStoreIdentityBackendHoldsNoKey(t *testing.T) {
	t.Parallel()

	const deployment = "0123456789abcdef0123456789abcdef"

	identity := t.TempDir()
	id := strings.Repeat("a", 32)

	k, err := sealing.NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}

	if err := sealing.Install(durablefile.Installer{}, sealing.Dir(identity), deployment, id, k); err != nil {
		t.Fatalf("Install: %v", err)
	}

	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: identity,
		Identity: &config.IdentityConfig{Backend: config.IdentitySSM}}}

	ring := SealingRing(t.Context(), cfg, deployment, nil)

	if _, err := ring.Key(id); !errors.Is(err, ErrSealingKeysNotHere) {
		t.Errorf("a key under the store identity backend: %v, want ErrSealingKeysNotHere", err)
	}

	// NOR BY A FINGERPRINT STATED FOR IT, as a rotation states its new key's.
	ring.Expect(id, sealing.Fingerprint(deployment, id, k))

	if _, err := ring.Key(id); !errors.Is(err, ErrSealingKeysNotHere) {
		t.Errorf("a key with a stated fingerprint under the store identity backend: %v, want ErrSealingKeysNotHere",
			err)
	}

	if _, err := ring.WrapNewDataKey(t.Context(), sealing.DataKeyPlace{Domain: sealing.DomainBrowserContexts, Owner: "context:1",
		DataKeyID: strings.Repeat("d", 32), KeyID: id}); !errors.Is(err, ErrSealingKeysNotHere) {
		t.Errorf("a new data key under the store identity backend: %v, want ErrSealingKeysNotHere", err)
	}
}
