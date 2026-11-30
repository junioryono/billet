package secretkeys_test

import (
	"bytes"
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
		"another header":   strings.Replace(string(body), lines[0], "billet-secret-key/2", 1),
		"another id":       strings.Replace(string(body), id, other, 1),
		"upper-case hex":   strings.Replace(string(body), lines[3], strings.ToUpper(lines[3]), 1),
		"a short key":      strings.Replace(string(body), lines[3], lines[3][:62], 1),
		"a zero key":       strings.Replace(string(body), lines[3], strings.Repeat("0", 64), 1),
		"a trailing line":  string(body) + "x\n",
		"no final newline": strings.TrimSuffix(string(body), "\n"),
	} {
		if _, err := secretkeys.Decode([]byte(mutated), deployment, id); err == nil {
			t.Errorf("%s was decoded", name)
		} else if strings.Contains(err.Error(), lines[3]) {
			t.Errorf("%s: the refusal quoted the key: %v", name, err)
		}
	}
}

func TestARetiredKeyStillOpensWhatItWrapped(t *testing.T) {
	t.Parallel()

	dir, id, k := installed(t)

	if err := secretkeys.Retire(durablefile.Installer{}, dir, id); err != nil {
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
	if err := secretkeys.Retire(durablefile.Installer{}, dir, id); err != nil {
		t.Errorf("a second retirement: %v", err)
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

	if err := secretkeys.Install(durablefile.Installer{}, linked, deployment, id, k); err == nil {
		t.Error("a key was installed through a link at the keys' directory")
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

	dir, keyID, _ := installed(t)
	ring := secretkeys.NewRing(filepath.Dir(dir), deployment)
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

	// ANOTHER DEPLOYMENT holding the same key file's bytes opens nothing.
	foreign := secretkeys.NewRing(filepath.Dir(dir), "fedcba9876543210fedcba9876543210")
	if _, err := foreign.OpenValue(dk, wrapped, place, sealed); err == nil {
		t.Error("another deployment's ring opened the value")
	}

	tampered := []byte(sealed)
	tampered[len(tampered)-3] ^= 1

	if _, err := ring.OpenValue(dk, wrapped, place, string(tampered)); err == nil {
		t.Error("a tampered ciphertext opened")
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

	dir, oldID, _ := installed(t)
	ring := secretkeys.NewRing(filepath.Dir(dir), deployment)

	newID, newKEK := newKey(t)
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
	ring := secretkeys.NewRing(identity, deployment)
	id, k := newKey(t)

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

	// HELD NOW: removing the file does not take it from the ring.
	if err := os.Remove(filepath.Join(secretkeys.Dir(identity), secretkeys.FileName(id))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if _, err := ring.Key(id); err != nil {
		t.Errorf("a key the ring held was read again: %v", err)
	}
}

func TestNoKeyIsRendered(t *testing.T) {
	t.Parallel()

	dir, id, k := installed(t)
	ring := secretkeys.NewRing(filepath.Dir(dir), deployment)
	ring.Hold(id, k)

	body, err := secretkeys.Encode(deployment, id, k)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	hexKey := strings.Split(string(body), "\n")[3]

	holder := struct {
		K secretkeys.Key
		R *secretkeys.Ring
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

	for verb, rendered := range map[string]string{
		"%v": fmt.Sprintf("[%v]", k), "%x": fmt.Sprintf("%x", k), "%#v": fmt.Sprintf("%#v", k),
		"%+v holder": fmt.Sprintf("%+v", holder), "%#v holder": fmt.Sprintf("%#v", holder),
		"%v ring": fmt.Sprintf("[%v]", ring), "%#v ring": fmt.Sprintf("%#v", ring), "json": string(marshalled),
		"slog": logged.String(),
	} {
		if strings.Contains(rendered, hexKey) || strings.Contains(rendered, string(raw)) {
			t.Errorf("%s rendered the key: %s", verb, rendered)
		}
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
