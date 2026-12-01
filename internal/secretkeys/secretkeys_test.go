package secretkeys_test

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/secretkeys"
	"github.com/junioryono/billet/internal/workspacesecret"
)

const deployment = "0123456789abcdef0123456789abcdef"

func newKey(t *testing.T) (string, secretkeys.Key) {
	t.Helper()

	id, err := secretkeys.NewID()
	if err != nil {
		t.Fatalf("draw an id: %v", err)
	}

	k, err := secretkeys.NewKey()
	if err != nil {
		t.Fatalf("draw a key: %v", err)
	}

	return id, k
}

// recorded is the fingerprints a ledger would have recorded for keys, read when
// asked, so a test may record a key after its ring was made.
func recorded(keys map[string]secretkeys.Key) secretkeys.Fingerprints {
	return func(id string) (string, error) {
		k, ok := keys[id]
		if !ok {
			return "", errors.New("the ledger names no such key")
		}

		return secretkeys.Fingerprint(deployment, id, k), nil
	}
}

func installed(t *testing.T) (dir, id string, k secretkeys.Key) {
	t.Helper()

	dir = secretkeys.Dir(t.TempDir())
	id, k = newKey(t)

	if err := secretkeys.Install(durablefile.Installer{}, dir, deployment, id, k); err != nil {
		t.Fatalf("install: %v", err)
	}

	return dir, id, k
}

func TestAKeyFileIsWrittenOnceAndOnlyItsOwnerReadsIt(t *testing.T) {
	t.Parallel()

	dir, id, k := installed(t)

	info, err := os.Stat(filepath.Join(dir, secretkeys.FileName(id)))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	if info.Mode().Perm() != 0o600 {
		t.Errorf("a key file is mode %o, not 0600", info.Mode().Perm())
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat the directory: %v", err)
	}

	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("the keys' directory is mode %o, not 0700", dirInfo.Mode().Perm())
	}

	// NEVER OVER ANOTHER FILE: the second install of the same id fails, and the first
	// key is what reads back.
	_, other := newKey(t)
	if err := secretkeys.Install(durablefile.Installer{}, dir, deployment, id, other); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("a second install of key %s: %v, want fs.ErrExist", id, err)
	}

	back, err := secretkeys.Read(dir, deployment, id)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if !sameKey(t, back, k) {
		t.Error("the key read back is not the one installed first")
	}
}

func TestAKeyThatCannotBeReadIsNeverReportedAbsent(t *testing.T) {
	t.Parallel()

	dir, id, _ := installed(t)
	path := filepath.Join(dir, secretkeys.FileName(id))

	if _, err := secretkeys.Read(dir, "fedcba9876543210fedcba9876543210", id); !errors.Is(err,
		secretkeys.ErrNotThisDeployment) {
		t.Errorf("another deployment's read: %v, want ErrNotThisDeployment", err)
	}

	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	_, err := secretkeys.Read(dir, deployment, id)
	if err == nil || errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("a group-readable key file: %v, want a refusal that is not absence", err)
	}

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	// A LINK AT THE NAME IS NOT THE KEY, and not its absence either.
	linkDir, linkID, _ := installed(t)
	target := filepath.Join(linkDir, secretkeys.FileName(linkID))
	moved := target + ".real"

	if err := os.Rename(target, moved); err != nil {
		t.Fatalf("rename: %v", err)
	}

	if err := os.Symlink(moved, target); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if _, err := secretkeys.Read(linkDir, deployment, linkID); err == nil || errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("a link at a key's name: %v, want a refusal that is not absence", err)
	}

	missing, _ := newKey(t)
	if _, err := secretkeys.Read(dir, deployment, missing); !errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("a key no file holds: %v, want ErrKeyAbsent", err)
	}

	if _, err := secretkeys.Read(dir, deployment, "NOT-AN-ID"); !errors.Is(err, secretkeys.ErrBadID) {
		t.Errorf("a malformed id: %v, want ErrBadID", err)
	}
}

func TestAKeyFileIsReadOnlyAsBilletWroteIt(t *testing.T) {
	t.Parallel()

	id, k := newKey(t)

	body, err := secretkeys.Encode(deployment, id, k)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	if _, err := secretkeys.Decode(body, deployment, id); err != nil {
		t.Fatalf("decode what was encoded: %v", err)
	}

	lines := strings.Split(string(body), "\n")
	other, _ := newKey(t)

	for name, mutated := range map[string]string{
		"another header": strings.Replace(string(body), lines[0], "billet-secret-key/2", 1),
		"another id":     strings.Replace(string(body), id, other, 1),
		"upper-case hex": strings.Replace(string(body), lines[3], strings.ToUpper(lines[3]), 1),
		"a short key":    strings.Replace(string(body), lines[3], lines[3][:62], 1),
		"a zero key": strings.Replace(strings.Replace(string(body), lines[3], strings.Repeat("0", 64), 1), lines[4],
			secretkeys.Fingerprint(deployment, id, secretkeys.Key{}), 1),
		"a trailing line":  string(body) + "x\n",
		"no final newline": strings.TrimSuffix(string(body), "\n"),
	} {
		// EACH REFUSED BY ITS OWN RULE, never by the fingerprint check behind it, which
		// a file that is no key's at all must not need.
		if _, err := secretkeys.Decode([]byte(mutated), deployment, id); err == nil {
			t.Errorf("%s was decoded", name)
		} else if errors.Is(err, secretkeys.ErrKeyMismatch) {
			t.Errorf("%s was refused only by its fingerprint: %v", name, err)
		} else if strings.Contains(err.Error(), lines[3]) {
			t.Errorf("%s: the refusal quoted the key: %v", name, err)
		}
	}

	// A DAMAGED KEY IS NOT A KEY: one digit of it changed, or the fingerprint changed
	// alone, and the file is refused as not holding the key it says, never read as a
	// key that happens to differ.
	flipped := []byte(lines[3])
	if flipped[10] == 'a' {
		flipped[10] = 'b'
	} else {
		flipped[10] = 'a'
	}

	for name, mutated := range map[string]string{
		"one digit of the key changed": strings.Replace(string(body), lines[3], string(flipped), 1),
		"another fingerprint":          strings.Replace(string(body), lines[4], strings.Repeat("f", 64), 1),
	} {
		if _, err := secretkeys.Decode([]byte(mutated), deployment, id); !errors.Is(err, secretkeys.ErrKeyMismatch) {
			t.Errorf("%s: %v, want ErrKeyMismatch", name, err)
		}
	}
}

func TestARetiredKeyStillOpensWhatItWrapped(t *testing.T) {
	t.Parallel()

	dir, id, k := installed(t)
	fp := secretkeys.Fingerprint(deployment, id, k)

	if err := secretkeys.Retire(durablefile.Installer{}, dir, deployment, id, fp); err != nil {
		t.Fatalf("retire: %v", err)
	}

	if _, err := os.Lstat(filepath.Join(dir, secretkeys.FileName(id))); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the retired key is still under its current name: %v", err)
	}

	back, err := secretkeys.Read(dir, deployment, id)
	if err != nil || !sameKey(t, back, k) {
		t.Fatalf("a retired key does not read back: %v", err)
	}

	current, retired, err := secretkeys.Present(dir)
	if err != nil || len(current) != 0 || len(retired) != 1 || retired[0] != id {
		t.Errorf("present: %v %v %v, want only %s retired", current, retired, err, id)
	}

	// AGAIN IS NOTHING.
	if err := secretkeys.Retire(durablefile.Installer{}, dir, deployment, id, fp); err != nil {
		t.Errorf("a second retirement: %v", err)
	}

	// UNLESS THE RETIRED FILE IS NOT THE KEY THE LEDGER RECORDED: an already-retired key
	// is proved by reading it as that key, not by finding a name.
	if err := secretkeys.Retire(durablefile.Installer{}, dir, deployment, id,
		strings.Repeat("e", 64)); !errors.Is(err, secretkeys.ErrKeyMismatch) {
		t.Errorf("a retired file the ledger recorded differently: %v, want ErrKeyMismatch", err)
	}
}

// A KEY IS MOVED ASIDE ONLY AS THE KEY THE LEDGER RECORDED, and only within real
// directories: a file holding another key stays where it is, and a key directory that
// is a link is refused, never followed.
func TestARetirementMovesOnlyTheRecordedKeyWithinRealDirectories(t *testing.T) {
	t.Parallel()

	dir, id, _ := installed(t)

	if err := secretkeys.Retire(durablefile.Installer{}, dir, deployment, id,
		strings.Repeat("e", 64)); !errors.Is(err, secretkeys.ErrKeyMismatch) {
		t.Errorf("retiring a file the ledger recorded differently: %v, want ErrKeyMismatch", err)
	}

	if _, err := os.Lstat(filepath.Join(dir, secretkeys.FileName(id))); err != nil {
		t.Errorf("the refused key was moved: %v", err)
	}

	if _, err := os.Lstat(filepath.Join(dir, secretkeys.RetiredName, secretkeys.FileName(id))); !errors.Is(err,
		fs.ErrNotExist) {
		t.Errorf("the refused key was linked aside: %v", err)
	}

	actual, lid, lk := installed(t)
	linked := secretkeys.Dir(t.TempDir())

	if err := os.Symlink(actual, linked); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := secretkeys.Retire(durablefile.Installer{}, linked, deployment, lid,
		secretkeys.Fingerprint(deployment, lid, lk)); err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Errorf("retiring through a linked key directory: %v, want the link refused", err)
	}

	if _, err := os.Lstat(filepath.Join(actual, secretkeys.RetiredName)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused retirement made the retired directory through the link: %v", err)
	}
}

func TestPresentListsOnlyKeyFiles(t *testing.T) {
	t.Parallel()

	dir, id, _ := installed(t)

	for _, name := range []string{"notes.txt", "ABCDEF0123456789ABCDEF0123456789.key", ".staged.key"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	current, retired, err := secretkeys.Present(dir)
	if err != nil || len(current) != 1 || current[0] != id || len(retired) != 0 {
		t.Errorf("present: %v %v %v, want only %s", current, retired, err, id)
	}

	if current, retired, err := secretkeys.Present(filepath.Join(t.TempDir(), "none")); err != nil ||
		len(current)+len(retired) != 0 {
		t.Errorf("an absent directory: %v %v %v, want nothing and no error", current, retired, err)
	}
}

func TestAKeysDirectoryOthersCanReachIsRefused(t *testing.T) {
	t.Parallel()

	dir := secretkeys.Dir(t.TempDir())
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	id, k := newKey(t)
	if err := secretkeys.Install(durablefile.Installer{}, dir, deployment, id, k); err == nil {
		t.Error("a key was installed in a directory its group can read")
	}

	linked := secretkeys.Dir(t.TempDir())
	if err := os.Symlink(t.TempDir(), linked); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := secretkeys.Install(durablefile.Installer{}, linked, deployment, id, k); err == nil ||
		!strings.Contains(err.Error(), "is a link") {
		t.Errorf("a key installed through a link at the keys' directory: %v, want the link refused", err)
	}
}

var place = workspacesecret.ValuePlace{
	SecretID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Scope: workspacesecret.Repository(42),
	Target: workspacesecret.TargetFile, Name: "api/.env", Version: 3, DataKeyID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
}

func dataKeyOf(keyID string) workspacesecret.DataKeyPlace {
	return workspacesecret.DataKeyPlace{DataKeyID: place.DataKeyID, KeyID: keyID, Scope: place.Scope}
}

func TestASealedValueOpensOnlyForThePlaceItWasSealedFor(t *testing.T) {
	t.Parallel()

	dir, keyID, keyKEK := installed(t)
	ring := secretkeys.NewRing(filepath.Dir(dir), deployment, recorded(map[string]secretkeys.Key{keyID: keyKEK}))
	dk := dataKeyOf(keyID)

	wrapped, err := ring.WrapNewDataKey(dk)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}

	value := workspacesecret.NewValue([]byte("JWT_SECRET_KEY=abc\n"))

	sealed, err := ring.SealValue(dk, wrapped, place, value)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	opened, err := ring.OpenValue(dk, wrapped, place, sealed)
	if err != nil || !bytes.Equal(opened.Reveal(), value.Reveal()) {
		t.Fatalf("open what was sealed: %v", err)
	}

	// EVERY ELEMENT OF THE PLACE IS BOUND: change any one and the value does not open.
	swapped := map[string]workspacesecret.ValuePlace{}

	for name, mutate := range map[string]func(*workspacesecret.ValuePlace){
		"another secret":  func(p *workspacesecret.ValuePlace) { p.SecretID = strings.Repeat("c", 32) },
		"another version": func(p *workspacesecret.ValuePlace) { p.Version = 2 },
		"another name":    func(p *workspacesecret.ValuePlace) { p.Name = "api/.env.local" },
		"another target":  func(p *workspacesecret.ValuePlace) { p.Target = workspacesecret.TargetEnv },
	} {
		p := place
		mutate(&p)
		swapped[name] = p
	}

	for name, p := range swapped {
		if _, err := ring.OpenValue(dk, wrapped, p, sealed); !errors.Is(err, secretkeys.ErrWrongKey) {
			t.Errorf("%s: %v, want ErrWrongKey", name, err)
		}
	}

	// ANOTHER SCOPE OR DATA KEY IS ANOTHER DATA KEY'S PLACE, refused before any key is
	// used.
	otherScope := place
	otherScope.Scope = workspacesecret.Repository(43)

	if _, err := ring.OpenValue(dk, wrapped, otherScope, sealed); !errors.Is(err, secretkeys.ErrWrongKey) {
		t.Errorf("another scope: %v, want ErrWrongKey", err)
	}

	// ANOTHER DEPLOYMENT's ring is refused the key file itself.
	foreign := secretkeys.NewRing(filepath.Dir(dir), "fedcba9876543210fedcba9876543210", nil)
	if _, err := foreign.OpenValue(dk, wrapped, place, sealed); !errors.Is(err, secretkeys.ErrNotThisDeployment) {
		t.Errorf("another deployment's ring: %v, want ErrNotThisDeployment", err)
	}

	// A TAMPERED CIPHERTEXT, still valid base64, fails authentication.
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	raw[len(raw)/2] ^= 1

	if _, err := ring.OpenValue(dk, wrapped, place, base64.StdEncoding.EncodeToString(raw)); !errors.Is(err,
		secretkeys.ErrWrongKey) {
		t.Errorf("a tampered ciphertext: %v, want ErrWrongKey", err)
	}
}

// A VALUE IS BOUND TO ITS DEPLOYMENT, SCOPE AND DATA KEY, each on its own: under the
// same data key, changing any one of them alone fails authentication.
func TestAValuesDeploymentScopeAndDataKeyAreEachBound(t *testing.T) {
	t.Parallel()

	dek, err := secretkeys.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	sealed, err := secretkeys.SealValue(dek, deployment, place, workspacesecret.NewValue([]byte("v")))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	if _, err := secretkeys.OpenValue(dek, deployment, place, sealed); err != nil {
		t.Fatalf("open what was sealed: %v", err)
	}

	otherScope, otherDataKey := place, place
	otherScope.Scope = workspacesecret.Repository(43)
	otherDataKey.DataKeyID = strings.Repeat("c", 32)

	for name, try := range map[string]func() error{
		"another deployment": func() error {
			_, err := secretkeys.OpenValue(dek, "fedcba9876543210fedcba9876543210", place, sealed)

			return err
		},
		"another scope": func() error {
			_, err := secretkeys.OpenValue(dek, deployment, otherScope, sealed)

			return err
		},
		"another data key": func() error {
			_, err := secretkeys.OpenValue(dek, deployment, otherDataKey, sealed)

			return err
		},
	} {
		if err := try(); !errors.Is(err, secretkeys.ErrWrongKey) {
			t.Errorf("%s: %v, want ErrWrongKey", name, err)
		}
	}
}

func TestAWrappedDataKeyOpensOnlyUnderItsKeyForItsScope(t *testing.T) {
	t.Parallel()

	kek, err := secretkeys.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	dek, err := secretkeys.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	dk := dataKeyOf(strings.Repeat("d", 32))

	wrapped, err := secretkeys.WrapDataKey(kek, deployment, dk, dek)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}

	back, err := secretkeys.UnwrapDataKey(kek, deployment, dk, wrapped)
	if err != nil || !sameKey(t, back, dek) {
		t.Fatalf("unwrap: %v", err)
	}

	other, err := secretkeys.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	for name, try := range map[string]func() error{
		"another key-encryption key": func() error {
			_, err := secretkeys.UnwrapDataKey(other, deployment, dk, wrapped)

			return err
		},
		"another deployment": func() error {
			_, err := secretkeys.UnwrapDataKey(kek, "fedcba9876543210fedcba9876543210", dk, wrapped)

			return err
		},
		"another scope": func() error {
			p := dk
			p.Scope = workspacesecret.Owner(1, 2)
			_, err := secretkeys.UnwrapDataKey(kek, deployment, p, wrapped)

			return err
		},
		"another data key id": func() error {
			p := dk
			p.DataKeyID = strings.Repeat("e", 32)
			_, err := secretkeys.UnwrapDataKey(kek, deployment, p, wrapped)

			return err
		},
		"another key id": func() error {
			p := dk
			p.KeyID = strings.Repeat("f", 32)
			_, err := secretkeys.UnwrapDataKey(kek, deployment, p, wrapped)

			return err
		},
	} {
		if err := try(); !errors.Is(err, secretkeys.ErrWrongKey) {
			t.Errorf("%s: %v, want ErrWrongKey", name, err)
		}
	}
}

func TestARotationRewrapsTheDataKeyAndTheValueStillOpens(t *testing.T) {
	t.Parallel()

	dir, oldID, oldKEK := installed(t)
	keys := map[string]secretkeys.Key{oldID: oldKEK}
	ring := secretkeys.NewRing(filepath.Dir(dir), deployment, recorded(keys))

	newID, newKEK := newKey(t)
	keys[newID] = newKEK
	if err := secretkeys.Install(durablefile.Installer{}, dir, deployment, newID, newKEK); err != nil {
		t.Fatalf("install the new key: %v", err)
	}

	from := dataKeyOf(oldID)

	wrapped, err := ring.WrapNewDataKey(from)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}

	sealed, err := ring.SealValue(from, wrapped, place, workspacesecret.NewValue([]byte("v")))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	rewrapped, err := ring.RewrapDataKey(from, wrapped, newID)
	if err != nil {
		t.Fatalf("rewrap: %v", err)
	}

	to := dataKeyOf(newID)

	opened, err := ring.OpenValue(to, rewrapped, place, sealed)
	if err != nil || string(opened.Reveal()) != "v" {
		t.Fatalf("the value does not open under the rewrapped data key: %v", err)
	}

	// THE REWRAPPED DATA KEY NAMES ITS NEW KEY: read as the old one's, it refuses.
	if _, err := ring.OpenValue(from, rewrapped, place, sealed); !errors.Is(err, secretkeys.ErrWrongKey) {
		t.Errorf("the rewrapped data key opened as the old key's: %v", err)
	}
}

func TestARingFindsAKeyWrittenAfterItWasMade(t *testing.T) {
	t.Parallel()

	identity := t.TempDir()
	keys := map[string]secretkeys.Key{}
	ring := secretkeys.NewRing(identity, deployment, recorded(keys))
	id, k := newKey(t)
	keys[id] = k

	if _, err := ring.Key(id); !errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Fatalf("a key not yet written: %v, want ErrKeyAbsent", err)
	}

	// ANOTHER PROCESS WRITES IT, as an operator's mint does while the control plane runs.
	if err := secretkeys.Install(durablefile.Installer{}, secretkeys.Dir(identity), deployment, id, k); err != nil {
		t.Fatalf("install: %v", err)
	}

	got, err := ring.Key(id)
	if err != nil || !sameKey(t, got, k) {
		t.Fatalf("the ring did not read the key written after it was made: %v", err)
	}

	// HELD NOW: removing the file does not take it from the ring, so what is sealed
	// under it still opens; but no NEW data key is wrapped under a key whose file has
	// gone, because its only copy may have gone with it.
	if err := os.Remove(filepath.Join(secretkeys.Dir(identity), secretkeys.FileName(id))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if _, err := ring.Key(id); err != nil {
		t.Errorf("a key the ring held was read again: %v", err)
	}

	if _, err := ring.WrapNewDataKey(dataKeyOf(id)); !errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("a new data key under a key whose file has gone: %v, want ErrKeyAbsent", err)
	}
}

// A RING HOLDS EVERY KEY FILE TO THE LEDGER'S FINGERPRINT: a file holding another key
// under the id is refused, and a fingerprint the caller states for a key it wrote
// stands in for the ledger's.
func TestARingRefusesAKeyFileTheLedgerDidNotRecord(t *testing.T) {
	t.Parallel()

	dir, id, k := installed(t)
	identity := filepath.Dir(dir)

	honest := secretkeys.NewRing(identity, deployment, func(string) (string, error) {
		return secretkeys.Fingerprint(deployment, id, k), nil
	})

	if _, err := honest.Key(id); err != nil {
		t.Fatalf("a key the ledger recorded: %v", err)
	}

	_, other := newKey(t)
	misled := secretkeys.NewRing(identity, deployment, func(string) (string, error) {
		return secretkeys.Fingerprint(deployment, id, other), nil
	})

	if _, err := misled.Key(id); !errors.Is(err, secretkeys.ErrKeyMismatch) {
		t.Errorf("a key file the ledger recorded differently: %v, want ErrKeyMismatch", err)
	}

	unasked := secretkeys.NewRing(identity, deployment, func(string) (string, error) {
		return "", errors.New("the ledger cannot be read")
	})

	if _, err := unasked.Key(id); err == nil || errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("a ledger that could not be asked: %v, want a refusal that is not absence", err)
	}

	// NO PROOF, NO KEY: a ring with no ledger to ask and nothing stated holds no file
	// to itself alone.
	if _, err := secretkeys.NewRing(identity, deployment, nil).Key(id); !errors.Is(err,
		secretkeys.ErrKeyMismatch) {
		t.Errorf("a key with no recorded or stated fingerprint: %v, want ErrKeyMismatch", err)
	}

	// A STATED FINGERPRINT HOLDS THE FILE AS THE LEDGER'S WOULD: a wrong one refuses.
	stated := secretkeys.NewRing(identity, deployment, nil)
	stated.Expect(id, secretkeys.Fingerprint(deployment, id, other))

	if _, err := stated.Key(id); !errors.Is(err, secretkeys.ErrKeyMismatch) {
		t.Errorf("a key file other than the one whose fingerprint was stated: %v, want ErrKeyMismatch", err)
	}

	unasked.Expect(id, secretkeys.Fingerprint(deployment, id, k))

	if _, err := unasked.Key(id); err != nil {
		t.Errorf("a key whose fingerprint the caller stated: %v", err)
	}
}

func TestNoKeyIsRendered(t *testing.T) {
	t.Parallel()

	dir, id, k := installed(t)
	ring := secretkeys.NewRing(filepath.Dir(dir), deployment, recorded(map[string]secretkeys.Key{id: k}))

	if _, err := ring.Key(id); err != nil {
		t.Fatalf("load the key into the ring: %v", err)
	}

	body, err := secretkeys.Encode(deployment, id, k)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	hexKey := strings.Split(string(body), "\n")[3]

	holder := struct {
		K secretkeys.Key
		R secretkeys.Ring
	}{k, ring}

	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "key", k, "ring", ring, "holder", holder)

	marshalled, err := json.Marshal(holder)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	raw, err := hex.DecodeString(hexKey)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	decimal := fmt.Sprintf("%v", raw)[1:]
	decimal = decimal[:len(decimal)-1]

	for verb, rendered := range map[string]string{
		"%v": fmt.Sprintf("[%v]", k), "%x": fmt.Sprintf("%x", k), "%d": fmt.Sprintf("%d", k),
		"%#v":        fmt.Sprintf("%#v", k),
		"%+v holder": fmt.Sprintf("%+v", holder), "%#v holder": fmt.Sprintf("%#v", holder),
		"%d holder": fmt.Sprintf("%d", holder),
		"%v ring":   fmt.Sprintf("[%v]", ring), "%#v ring": fmt.Sprintf("%#v", ring), "json": string(marshalled),
		"slog": logged.String(),
	} {
		if strings.Contains(rendered, hexKey) || strings.Contains(rendered, string(raw)) ||
			strings.Contains(rendered, decimal) {
			t.Errorf("%s rendered the key: %s", verb, rendered)
		}

		if !strings.Contains(rendered, "redacted") && !strings.Contains(rendered, "secretkeys.Ring{") {
			t.Errorf("%s rendered %q, neither the redaction nor where the ring reads", verb, rendered)
		}
	}

	// A VERB THAT DOES NOT FIT turns the key's methods off, and fmt prints it as it is:
	// a pointer, never the bytes. (The formats are variables, or vet refuses them.)
	for _, bad := range []string{"%p", "%w", "%t"} {
		for name, rendered := range map[string]string{
			"key": fmt.Sprintf(bad, k), "holder": fmt.Sprintf(bad, holder), "error": fmt.Errorf(bad, k).Error(),
		} {
			if strings.Contains(rendered, hexKey) || strings.Contains(rendered, decimal) ||
				strings.Contains(rendered, fmt.Sprintf("%#v", raw)[8:]) {
				t.Errorf("%s of the %s rendered the key: %s", bad, name, rendered)
			}
		}
	}
}

// A KEY DIRECTORY THAT IS A LINK, AND A RETIRED KEY THAT CANNOT BE READ, ARE NEVER
// READ AS A KEY'S ABSENCE: only a directory proved absent, or a name proved not there,
// is.
func TestAKeyBehindALinkOrUnreadableWhenRetiredIsNotAbsent(t *testing.T) {
	t.Parallel()

	dir, id, k := installed(t)

	linkedIdentity := t.TempDir()
	if err := os.Symlink(dir, secretkeys.Dir(linkedIdentity)); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if _, err := secretkeys.Read(secretkeys.Dir(linkedIdentity), deployment, id); err == nil ||
		errors.Is(err, secretkeys.ErrKeyAbsent) || !strings.Contains(err.Error(), "is a link") {
		t.Errorf("a key read through a linked directory: %v, want the link refused, not absence", err)
	}

	dangling := t.TempDir()
	if err := os.Symlink(filepath.Join(dangling, "nowhere"), secretkeys.Dir(dangling)); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if _, err := secretkeys.Read(secretkeys.Dir(dangling), deployment, id); err == nil ||
		errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("a key read through a dangling link: %v, want a refusal that is not absence", err)
	}

	if err := secretkeys.Retire(durablefile.Installer{}, dir, deployment, id,
		secretkeys.Fingerprint(deployment, id, k)); err != nil {
		t.Fatalf("retire: %v", err)
	}

	if err := os.Chmod(filepath.Join(dir, secretkeys.RetiredName, secretkeys.FileName(id)), 0o640); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	if _, err := secretkeys.Read(dir, deployment, id); err == nil || errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("a retired key its group can read: %v, want a refusal that is not absence", err)
	}
}

// A RETIREMENT CUT SHORT BETWEEN ITS LINK AND ITS REMOVAL IS FINISHED by the next one,
// and two different files under the two names are refused, neither moved.
func TestARetirementCutShortIsFinishedAndTwoFilesAreRefused(t *testing.T) {
	t.Parallel()

	dir, id, k := installed(t)
	retired := filepath.Join(dir, secretkeys.RetiredName)

	if err := os.Mkdir(retired, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.Link(filepath.Join(dir, secretkeys.FileName(id)), filepath.Join(retired,
		secretkeys.FileName(id))); err != nil {
		t.Fatalf("link: %v", err)
	}

	if err := secretkeys.Retire(durablefile.Installer{}, dir, deployment, id,
		secretkeys.Fingerprint(deployment, id, k)); err != nil {
		t.Fatalf("finish the retirement: %v", err)
	}

	current, retiredIDs, err := secretkeys.Present(dir)
	if err != nil || len(current) != 0 || len(retiredIDs) != 1 {
		t.Errorf("after finishing: %v current, %v retired, %v", current, retiredIDs, err)
	}

	if back, err := secretkeys.Read(dir, deployment, id); err != nil || !sameKey(t, back, k) {
		t.Errorf("the finished retirement's key: %v", err)
	}

	two, otherID, otherCurrent := installed(t)
	if err := os.Mkdir(filepath.Join(two, secretkeys.RetiredName), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	_, other := newKey(t)

	body, err := secretkeys.Encode(deployment, otherID, other)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	if err := os.WriteFile(filepath.Join(two, secretkeys.RetiredName, secretkeys.FileName(otherID)), body,
		0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := secretkeys.Retire(durablefile.Installer{}, two, deployment, otherID,
		secretkeys.Fingerprint(deployment, otherID, otherCurrent)); err == nil ||
		!strings.Contains(err.Error(), "two different files") {
		t.Errorf("two different files under the current and the retired name: %v, want them refused", err)
	}

	if _, err := os.Lstat(filepath.Join(two, secretkeys.FileName(otherID))); err != nil {
		t.Errorf("the current key was moved or removed: %v", err)
	}

	// A KEY NO FILE HOLDS IS ABSENT, and its retirement makes nothing: no retired
	// directory is left where none was.
	bare, _, _ := installed(t)
	missing, _ := newKey(t)
	if err := secretkeys.Retire(durablefile.Installer{}, bare, deployment, missing,
		strings.Repeat("e", 64)); !errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("retiring a key no file holds: %v, want ErrKeyAbsent", err)
	}

	if _, err := os.Lstat(filepath.Join(bare, secretkeys.RetiredName)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("retiring an absent key made the retired directory: %v", err)
	}

	if err := secretkeys.Retire(durablefile.Installer{}, two, deployment, missing, strings.Repeat("e", 64)); !errors.Is(err,
		secretkeys.ErrKeyAbsent) {
		t.Errorf("retiring a key no file holds: %v, want ErrKeyAbsent", err)
	}
}

func sameKey(t *testing.T, a, b secretkeys.Key) bool {
	t.Helper()

	ea, err := secretkeys.Encode(deployment, strings.Repeat("a", 32), a)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	eb, err := secretkeys.Encode(deployment, strings.Repeat("a", 32), b)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	return bytes.Equal(ea, eb)
}

// A KEY LISTING GOES THROUGH REAL DIRECTORIES, and a key file its owner cannot read is
// refused, never read as absent.
func TestAListingAndAReadHoldToWhatBilletWrites(t *testing.T) {
	t.Parallel()

	dir, _, _ := installed(t)

	if err := os.Symlink(t.TempDir(), filepath.Join(dir, secretkeys.RetiredName)); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if _, _, err := secretkeys.Present(dir); err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Errorf("a listing through a linked retired directory: %v, want the link refused", err)
	}

	other, oid, _ := installed(t)
	if err := os.Chmod(filepath.Join(other, secretkeys.FileName(oid)), 0o200); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	if _, err := secretkeys.Read(other, deployment, oid); err == nil || errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("a key file its owner cannot read: %v, want it refused, not absent", err)
	}
}
