// Package secretkeys keeps workspace secrets' keys outside the ledger (#1008): the
// key-encryption keys, one file each under the control plane's identity directory,
// and the sealing that binds every wrapped data key and every value to where it
// belongs.
//
// TWO LEVELS. Each value is sealed under its scope's data key, and each data key is
// wrapped under a key-encryption key. The ledger holds the wrapped data keys and the
// sealed values and never a key-encryption key, so a copy of the ledger (an archive,
// a replica, a dump) opens nothing on its own, and rotating a key-encryption key
// re-wraps data keys without touching a value.
//
// EVERYTHING SEALED NAMES WHERE IT BELONGS. A wrapped data key's associated data is
// the deployment, its own id, the key-encryption key's id and its scope; a value's is
// the deployment, the secret's id, its scope, its target, its version and the data
// key's id. A ledger writer can therefore not swap one row's ciphertext into
// another's, or carry a row into another deployment. It can put back an older
// version and its ciphertext together: that is a rollback of the ledger, which
// nothing short of an outside record could tell.
//
// THREE ANSWERS, NEVER TWO. A key file that is proved absent is ErrKeyAbsent; a
// ciphertext that does not authenticate under the key and the place it names is
// ErrWrongKey; anything else (a file that cannot be read, a malformed one) is an
// error that is neither, and no caller reads it as either.
package secretkeys

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// KeyLen is every key's length: AES-256.
const KeyLen = 32

// Key is a key's bytes: a key-encryption key or a data key.
//
// IT REDACTS ITSELF ON EVERY RENDERING, on a value receiver, like every type here
// that holds a credential.
type Key struct{ b [KeyLen]byte }

// NewKey draws a key from the system's random source.
func NewKey() (Key, error) {
	var k Key
	if _, err := rand.Read(k.b[:]); err != nil {
		return Key{}, fmt.Errorf("secretkeys: draw a key: %w", err)
	}

	return k, nil
}

// zero reports whether k was never set: a zero key seals nothing.
func (k Key) zero() bool { return k.b == [KeyLen]byte{} }

const redactedKey = "[redacted secret key]"

// String covers %v and %s.
func (Key) String() string { return redactedKey }

// GoString covers %#v.
func (Key) GoString() string { return redactedKey }

// Format covers every other verb.
func (Key) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(f, redactedKey)
}

// MarshalJSON renders the redaction.
func (Key) MarshalJSON() ([]byte, error) { return json.Marshal(redactedKey) }

// LogValue is the slog-safe rendering.
func (Key) LogValue() slog.Value { return slog.StringValue(redactedKey) }

// IDLength is a key's id: 32 lowercase hexadecimal digits.
const IDLength = 32

var idRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ErrBadID is an id that is not 32 lowercase hexadecimal digits.
var ErrBadID = errors.New("secretkeys: a key's id is 32 lowercase hexadecimal digits")

// CheckID refuses anything but a key id.
func CheckID(id string) error {
	if !idRe.MatchString(id) {
		return ErrBadID
	}

	return nil
}

// NewID draws a key's id.
func NewID() (string, error) {
	buf := make([]byte, IDLength/2)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("secretkeys: draw an id: %w", err)
	}

	return hex.EncodeToString(buf), nil
}

// The layout under an identity directory. A retired key is moved aside, never
// deleted: a ledger put back over itself (`billet local recover`) can still name it.
const (
	DirName     = "secret-keys"
	RetiredName = "retired"
	fileSuffix  = ".key"
	dirMode     = 0o700
	fileMode    = 0o600
	// fileHeader is the first line of every key file, so nothing else is read as one.
	fileHeader = "billet-secret-key/1"
	// maxKeyFile bounds a key file: the header, a deployment, an id and a key.
	maxKeyFile = 512
)

// Dir is where an identity directory's keys are.
func Dir(identityDir string) string { return filepath.Join(identityDir, DirName) }

// FileName is a key's file name.
func FileName(id string) string { return id + fileSuffix }

var (
	// ErrKeyAbsent is a key whose file is proved not there, in the key directory or
	// among the retired ones. A key the ledger names and no file holds opens nothing.
	ErrKeyAbsent = errors.New("secretkeys: no file holds the key")
	// ErrWrongKey is a ciphertext that does not authenticate under the key and the
	// place it names: another key, another row, another deployment, or a tampered
	// ciphertext.
	ErrWrongKey = errors.New("secretkeys: the ciphertext does not open under that key for that place")
	// ErrNotThisDeployment is a key file written for another deployment.
	ErrNotThisDeployment = errors.New("secretkeys: the key file belongs to another deployment")
)

// Encode is a key file's contents: the header, the deployment, the id and the key.
func Encode(deployment, id string, k Key) ([]byte, error) {
	if err := CheckID(id); err != nil {
		return nil, err
	}

	if strings.TrimSpace(deployment) == "" || strings.ContainsAny(deployment, "\r\n") {
		return nil, errors.New("secretkeys: a key file names its deployment on one line")
	}

	if k.zero() {
		return nil, errors.New("secretkeys: a zero key is no key")
	}

	return []byte(fileHeader + "\n" + deployment + "\n" + id + "\n" + hex.EncodeToString(k.b[:]) + "\n"), nil
}

// Decode reads a key file's contents, held to the deployment and the id the reader
// asked for. Nothing of the contents is quoted in an error.
func Decode(body []byte, deployment, id string) (Key, error) {
	lines := strings.Split(string(body), "\n")
	if len(lines) != 5 || lines[0] != fileHeader || lines[4] != "" {
		return Key{}, errors.New("secretkeys: the key file is not one billet wrote")
	}

	if lines[1] != deployment {
		return Key{}, ErrNotThisDeployment
	}

	if lines[2] != id {
		return Key{}, errors.New("secretkeys: the key file holds another key than its name says")
	}

	raw, err := hex.DecodeString(lines[3])
	if err != nil || len(raw) != KeyLen || strings.ToLower(lines[3]) != lines[3] {
		return Key{}, errors.New("secretkeys: the key file's key is not 32 bytes of lowercase hexadecimal")
	}

	var k Key

	copy(k.b[:], raw)

	if k.zero() {
		return Key{}, errors.New("secretkeys: the key file holds a zero key")
	}

	return k, nil
}

// Install writes a key's file into dir, which it creates mode 0700, durably and never
// over another file: a key, once named in a ledger, is the only copy of what opens
// its values. The caller holds the identity directory's exclusion.
func Install(inst durablefile.Installer, dir, deployment, id string, k Key) error {
	body, err := Encode(deployment, id, k)
	if err != nil {
		return err
	}

	if err := EnsureDir(inst, dir); err != nil {
		return err
	}

	_, err = inst.InstallNew(dir, FileName(id), fileMode, func(w io.Writer) error {
		_, werr := w.Write(body)

		return werr
	})
	if err != nil {
		return fmt.Errorf("secretkeys: install key %s: %w", id, err)
	}

	return nil
}

// EnsureDir creates dir mode 0700 and commits the entries that name it, and refuses
// one that is a link, is not a directory, or that another account could reach.
func EnsureDir(inst durablefile.Installer, dir string) error {
	if err := inst.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("secretkeys: create %s: %w", dir, err)
	}

	return checkDir(dir)
}

// checkDir holds dir to a directory, not a link, that only its owner reaches.
func checkDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("secretkeys: examine %s: %w", dir, err)
	}

	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("secretkeys: %s is a link; the keys' directory is named directly", dir)
	case !info.IsDir():
		return fmt.Errorf("secretkeys: %s is not a directory", dir)
	case info.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("secretkeys: %s is mode %o; the keys' directory is its owner's alone (0700)", dir,
			info.Mode().Perm())
	}

	return nil
}

// Read reads a key from dir, or from its retired keys. It answers ErrKeyAbsent only
// when neither holds a file of that name, and refuses a file another account could
// read, a link, or one written for another deployment.
func Read(dir, deployment, id string) (Key, error) {
	if err := CheckID(id); err != nil {
		return Key{}, err
	}

	k, _, err := readFile(dir, deployment, id)

	return k, err
}

// readFile is a key and the file's bytes, from dir or its retired keys, under Read's
// rules.
func readFile(dir, deployment, id string) (Key, []byte, error) {
	k, body, err := readOne(filepath.Join(dir, FileName(id)), deployment, id)
	if !errors.Is(err, fs.ErrNotExist) {
		return k, body, err
	}

	k, body, err = readOne(filepath.Join(dir, RetiredName, FileName(id)), deployment, id)
	if errors.Is(err, fs.ErrNotExist) {
		return Key{}, nil, fmt.Errorf("%w: key %s", ErrKeyAbsent, id)
	}

	return k, body, err
}

func readOne(path, deployment, id string) (Key, []byte, error) {
	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		// THE NOT-THERE CASE ALONE IS ABSENCE; every other failure says so, wrapped
		// as itself.
		return Key{}, nil, fmt.Errorf("secretkeys: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	if info.Mode().Perm()&0o077 != 0 {
		return Key{}, nil, fmt.Errorf("secretkeys: %s is mode %o; a key file is its owner's alone (0600)", path,
			info.Mode().Perm())
	}

	body, err := regularfile.ReadAllLimited(f, path, maxKeyFile)
	if err != nil {
		return Key{}, nil, fmt.Errorf("secretkeys: read %s: %w", path, err)
	}

	k, err := Decode(body, deployment, id)
	if err != nil {
		return Key{}, nil, fmt.Errorf("%s: %w", path, err)
	}

	return k, body, nil
}

// Retire moves a key's file into dir's retired keys, which it creates mode 0700, and
// commits both directories. It never deletes: a ledger put back over itself can name
// a key a later rotation retired. A key already retired is no error.
func Retire(inst durablefile.Installer, dir, id string) error {
	if err := CheckID(id); err != nil {
		return err
	}

	retired := filepath.Join(dir, RetiredName)
	if err := EnsureDir(inst, retired); err != nil {
		return err
	}

	from, to := filepath.Join(dir, FileName(id)), filepath.Join(retired, FileName(id))

	if _, err := os.Lstat(to); err == nil {
		if _, err := os.Lstat(from); errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("secretkeys: key %s is both current and retired; neither is moved", id)
	}

	// A HARD LINK, NOT A RENAME, so nothing is replaced and the key is never without a
	// name: the link is made and committed before the old name goes.
	if err := os.Link(from, to); err != nil {
		return fmt.Errorf("secretkeys: retire key %s: %w", id, err)
	}

	if err := inst.SyncDirectory(retired); err != nil {
		return fmt.Errorf("secretkeys: commit the retired key %s: %w", id, err)
	}

	if err := os.Remove(from); err != nil {
		return fmt.Errorf("secretkeys: remove key %s's current name: %w", id, err)
	}

	return inst.SyncDirectory(dir)
}

// Present is the ids of the key files in dir and in its retired keys, each sorted:
// what `billet workspaces secrets key status` compares with the ledger's registry.
// A name that is not a key file's is not listed.
func Present(dir string) ([]string, []string, error) {
	current, err := keyFilesIn(dir)
	if err != nil {
		return nil, nil, err
	}

	retired, err := keyFilesIn(filepath.Join(dir, RetiredName))

	return current, retired, err
}

func keyFilesIn(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("secretkeys: list %s: %w", dir, err)
	}

	var ids []string

	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), fileSuffix); ok && CheckID(id) == nil && e.Type().IsRegular() {
			ids = append(ids, id)
		}
	}

	return ids, nil
}

// dataKeyAD is a wrapped data key's associated data: the deployment and its place.
func dataKeyAD(deployment string, p workspacesecret.DataKeyPlace) []byte {
	return fields("billet-secret-dek/1", deployment, p.DataKeyID, p.KeyID, string(p.Scope.Kind), p.Scope.ID())
}

// valueAD is a sealed value's associated data: the deployment and its place.
func valueAD(deployment string, p workspacesecret.ValuePlace) []byte {
	return fields("billet-secret-value/1", deployment, p.SecretID, string(p.Scope.Kind), p.Scope.ID(),
		string(p.Target), p.Name, strconv.FormatInt(p.Version, 10), p.DataKeyID)
}

// fields is an unambiguous encoding of a list of strings: each one's length, then
// its bytes. Two different lists never encode alike, whatever their contents, which a
// separator could not promise.
func fields(values ...string) []byte {
	var b bytes.Buffer

	for _, v := range values {
		b.Write(binary.AppendUvarint(nil, uint64(len(v))))
		b.WriteString(v)
	}

	return b.Bytes()
}

func aead(k Key) (cipher.AEAD, error) {
	if k.zero() {
		return nil, errors.New("secretkeys: a zero key seals nothing")
	}

	block, err := aes.NewCipher(k.b[:])
	if err != nil {
		return nil, fmt.Errorf("secretkeys: %w", err)
	}

	// A FRESH RANDOM NONCE FOR EVERY SEAL, carried in front of the ciphertext.
	return cipher.NewGCMWithRandomNonce(block)
}

func seal(k Key, ad, plaintext []byte) (string, error) {
	a, err := aead(k)
	if err != nil {
		return "", err
	}

	return base64.StdEncoding.EncodeToString(a.Seal(nil, nil, plaintext, ad)), nil
}

func open(k Key, ad []byte, sealed string) ([]byte, error) {
	a, err := aead(k)
	if err != nil {
		return nil, err
	}

	raw, err := base64.StdEncoding.Strict().DecodeString(sealed)
	if err != nil {
		return nil, errors.New("secretkeys: the ciphertext is not base64")
	}

	plain, err := a.Open(nil, nil, raw, ad)
	if err != nil {
		return nil, ErrWrongKey
	}

	return plain, nil
}

// WrapDataKey wraps a data key under a key-encryption key, for the deployment and
// the place it names.
func WrapDataKey(kek Key, deployment string, place workspacesecret.DataKeyPlace, dek Key) (string, error) {
	if dek.zero() {
		return "", errors.New("secretkeys: a zero data key is no key")
	}

	return seal(kek, dataKeyAD(deployment, place), dek.b[:])
}

// UnwrapDataKey opens a wrapped data key, refusing one wrapped for another place or
// another deployment.
func UnwrapDataKey(kek Key, deployment string, place workspacesecret.DataKeyPlace, wrapped string) (Key, error) {
	raw, err := open(kek, dataKeyAD(deployment, place), wrapped)
	if err != nil {
		return Key{}, err
	}

	if len(raw) != KeyLen {
		return Key{}, errors.New("secretkeys: a wrapped data key is not 32 bytes")
	}

	var k Key

	copy(k.b[:], raw)

	return k, nil
}

// SealValue seals a value under a data key, for the deployment and the place it
// names.
func SealValue(dek Key, deployment string, place workspacesecret.ValuePlace, v workspacesecret.Value) (string,
	error,
) {
	return seal(dek, valueAD(deployment, place), v.Reveal())
}

// OpenValue opens a sealed value, refusing one sealed for another place or another
// deployment.
func OpenValue(dek Key, deployment string, place workspacesecret.ValuePlace, sealed string) (workspacesecret.Value,
	error,
) {
	raw, err := open(dek, valueAD(deployment, place), sealed)
	if err != nil {
		return workspacesecret.Value{}, err
	}

	return workspacesecret.NewValue(raw), nil
}

// Ring is the key-encryption keys one process holds, read from an identity
// directory's key files when first asked for.
//
// IT READS AGAIN WHEN ASKED FOR A KEY IT DOES NOT HOLD, because another process (an
// operator's mint, rotation or import) writes keys while the control plane runs, and
// a ring that loaded once would refuse every value sealed under them until a restart.
// A read is an observer's: it takes no lock and creates nothing.
type Ring struct {
	deployment string
	dir        string

	mu   sync.Mutex
	keys map[string]Key
}

// NewRing is the ring of the keys under identityDir, for deployment.
func NewRing(identityDir, deployment string) *Ring {
	return &Ring{deployment: deployment, dir: Dir(identityDir), keys: map[string]Key{}}
}

// Deployment is the deployment the ring opens keys for.
func (r *Ring) Deployment() string { return r.deployment }

// Dir is where the ring reads keys from.
func (r *Ring) Dir() string { return r.dir }

// Key answers a key-encryption key by its id.
func (r *Ring) Key(id string) (Key, error) {
	r.mu.Lock()
	k, ok := r.keys[id]
	r.mu.Unlock()

	if ok {
		return k, nil
	}

	k, err := Read(r.dir, r.deployment, id)
	if err != nil {
		return Key{}, err
	}

	r.mu.Lock()
	r.keys[id] = k
	r.mu.Unlock()

	return k, nil
}

// WrapNewDataKey draws a data key and wraps it under the key-encryption key the
// place names, for the ring's deployment.
func (r *Ring) WrapNewDataKey(place workspacesecret.DataKeyPlace) (string, error) {
	kek, err := r.Key(place.KeyID)
	if err != nil {
		return "", err
	}

	dek, err := NewKey()
	if err != nil {
		return "", err
	}

	return WrapDataKey(kek, r.deployment, place, dek)
}

// RewrapDataKey opens a data key wrapped for place and wraps it again under the
// key-encryption key toKeyID, which is all a rotation changes.
func (r *Ring) RewrapDataKey(place workspacesecret.DataKeyPlace, wrapped, toKeyID string) (string, error) {
	dek, err := r.dataKey(place, wrapped)
	if err != nil {
		return "", err
	}

	to := place
	to.KeyID = toKeyID

	kek, err := r.Key(toKeyID)
	if err != nil {
		return "", err
	}

	return WrapDataKey(kek, r.deployment, to, dek)
}

// SealValue seals v under the data key wrapped for dataKey, for the place.
func (r *Ring) SealValue(dataKey workspacesecret.DataKeyPlace, wrapped string, place workspacesecret.ValuePlace,
	v workspacesecret.Value,
) (string, error) {
	if place.DataKeyID != dataKey.DataKeyID || place.Scope != dataKey.Scope {
		return "", errors.New("secretkeys: a value is sealed only under its own scope's data key")
	}

	dek, err := r.dataKey(dataKey, wrapped)
	if err != nil {
		return "", err
	}

	return SealValue(dek, r.deployment, place, v)
}

// OpenValue opens a value sealed under the data key wrapped for dataKey, for the
// place.
func (r *Ring) OpenValue(dataKey workspacesecret.DataKeyPlace, wrapped string, place workspacesecret.ValuePlace,
	sealed string,
) (workspacesecret.Value, error) {
	if place.DataKeyID != dataKey.DataKeyID || place.Scope != dataKey.Scope {
		return workspacesecret.Value{}, ErrWrongKey
	}

	dek, err := r.dataKey(dataKey, wrapped)
	if err != nil {
		return workspacesecret.Value{}, err
	}

	return OpenValue(dek, r.deployment, place, sealed)
}

func (r *Ring) dataKey(place workspacesecret.DataKeyPlace, wrapped string) (Key, error) {
	kek, err := r.Key(place.KeyID)
	if err != nil {
		return Key{}, err
	}

	return UnwrapDataKey(kek, r.deployment, place, wrapped)
}

// Hold puts a key this process wrote into the ring, so its next use reads nothing.
func (r *Ring) Hold(id string, k Key) {
	r.mu.Lock()
	r.keys[id] = k
	r.mu.Unlock()
}

// String names the ring by where it reads, never by a key.
func (r *Ring) String() string { return "secretkeys.Ring{" + r.dir + "}" }

// GoString covers %#v, which would otherwise print the map.
func (r *Ring) GoString() string { return r.String() }

// Format covers every other verb.
func (r *Ring) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(f, r.String())
}

// MarshalJSON renders where it reads, never a key.
func (r *Ring) MarshalJSON() ([]byte, error) { return json.Marshal(r.String()) }

// LogValue is the slog-safe rendering.
func (r *Ring) LogValue() slog.Value { return slog.StringValue(r.String()) }
