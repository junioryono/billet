// Package sealing is billet's one envelope encryption for what it keeps at rest on
// someone's behalf (#1024): workspace secrets (#1024) and browser contexts (#1023)
// seal through it and nothing else. It holds the key-encryption keys (in this
// package, one file each under the control plane's identity directory) and the
// sealing that binds every wrapped data key and every value to where it belongs.
//
// TWO LEVELS. Each value is sealed under its owner's data key, and each data key is
// wrapped under a key-encryption key. The ledger holds the wrapped data keys and what
// is sealed and never a key-encryption key, so a copy of the ledger (an archive, a
// replica, a dump) opens nothing on its own; rotating a key-encryption key re-wraps
// data keys without touching a value; and destroying an owner's data key
// (crypto-shredding) leaves nothing sealed under it that this ledger opens.
//
// EVERYTHING SEALED NAMES WHERE IT BELONGS, each binding a named field. A wrapped data
// key's associated data is the deployment, its domain and owner, its own id and the
// key-encryption key's id; a value's is the deployment, its domain and owner, the data
// key's id, and the fields its caller names (a row's id, its name, the version it
// is). A ledger writer can therefore not swap one row's ciphertext into another's, or
// carry a row into another deployment, domain or owner. It can put back an older
// version and its ciphertext together: that is a rollback of the ledger, which nothing
// short of an outside record could tell.
//
// THREE ANSWERS, NEVER TWO. A key file that is proved absent is ErrKeyAbsent; a
// ciphertext that does not authenticate under the key and the place it names is
// ErrWrongKey; anything else (a file that cannot be read, a malformed one) is an
// error that is neither, and no caller reads it as either.
package sealing

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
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
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
)

// KeyLen is every key's length: AES-256.
const KeyLen = 32

// Key is a key's bytes: a key-encryption key or a data key.
//
// IT REDACTS ITSELF ON EVERY RENDERING, on a value receiver, like every type here
// that holds a credential, and its bytes are two private pointers deep, as Value's
// are, so a rendering with its methods turned off shows a pointer and never the key:
// fmt's refusal of a verb that does not fit prints the value it refused, following
// one pointer to an array, slice, struct or map, and never a second (measured
// 2026-12-01, the pinned toolchain).
type Key struct{ b **[KeyLen]byte }

// KeyFromBytes is a key of raw's 32 bytes, as a key-management service answered them;
// raw is not kept.
func KeyFromBytes(raw []byte) (Key, error) {
	if len(raw) != KeyLen {
		return Key{}, fmt.Errorf("sealing: a key is %d bytes, not %d", KeyLen, len(raw))
	}

	return keyFrom(raw), nil
}

// NewKey draws a key from the system's random source.
func NewKey() (Key, error) {
	b := new([KeyLen]byte)
	k := Key{b: &b}

	if _, err := rand.Read(b[:]); err != nil {
		return Key{}, fmt.Errorf("sealing: draw a key: %w", err)
	}

	return k, nil
}

// Reveal is a copy of the key's bytes, for a key-management service's request (a data
// key it wraps), and for nothing that renders or keeps them.
func (k Key) Reveal() []byte { return slices.Clone(k.bytes()) }

// keyFrom is a key holding a copy of raw, which is KeyLen bytes.
func keyFrom(raw []byte) Key {
	b := new([KeyLen]byte)
	k := Key{b: &b}
	copy(b[:], raw)

	return k
}

// bytes is the key's bytes; a zero Key's are zeros.
func (k Key) bytes() []byte {
	if k.b == nil || *k.b == nil {
		return make([]byte, KeyLen)
	}

	return (*k.b)[:]
}

// zero reports whether k was never set: a zero key seals nothing.
func (k Key) zero() bool { return k.b == nil || *k.b == nil || **k.b == [KeyLen]byte{} }

const redactedKey = "[redacted sealing key]"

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
var ErrBadID = errors.New("sealing: a key's id is 32 lowercase hexadecimal digits")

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
		return "", fmt.Errorf("sealing: draw an id: %w", err)
	}

	return hex.EncodeToString(buf), nil
}

// The layout under an identity directory. A retired key is moved aside, never
// deleted: a ledger put back over itself (`billet local recover`) can still name it.
const (
	DirName     = "sealing-keys"
	RetiredName = "retired"
	fileSuffix  = ".key"
	dirMode     = 0o700
	fileMode    = 0o600
	// fileHeader is the first line of every key file, so nothing else is read as one.
	fileHeader = "billet-sealing-key/1"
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
	ErrKeyAbsent = errors.New("sealing: no file holds the key")
	// ErrWrongKey is a ciphertext that does not authenticate under the key and the
	// place it names: another key, another row, another deployment, or a tampered
	// ciphertext.
	ErrWrongKey = errors.New("sealing: the ciphertext does not open under that key for that place")
	// ErrNotThisDeployment is a key file written for another deployment.
	ErrNotThisDeployment = errors.New("sealing: the key file belongs to another deployment")
	// ErrKeyMismatch is a key file whose key is not the one the ledger recorded for its
	// id: a damaged file, or another key under the name.
	ErrKeyMismatch = errors.New("sealing: the key file does not hold the key the ledger recorded for it")
	// ErrKeyUnusable means a key-management service refused because of the key itself:
	// disabled, pending deletion, not found or not a key for encryption. Nothing sealed
	// under it opens while that is so.
	ErrKeyUnusable = errors.New("sealing: the key-management service will not use the key")
	// ErrMalformed is a sealed value or a wrapped data key that is not one billet wrote:
	// not base64, or a data key of the wrong length. It never opens.
	ErrMalformed = errors.New("sealing: not a value billet sealed")
)

// Fingerprint commits to a key without revealing it: an HMAC of the deployment and
// the id under the key itself. The ledger records it when it names the key, and the
// key's file carries it, so a damaged file, or another key under the id, is refused
// before anything is sealed under it or anything reports it held.
func Fingerprint(deployment, id string, k Key) string {
	m := hmac.New(sha256.New, k.bytes())
	m.Write(fields("billet-sealing-key-fingerprint/1", deployment, id))

	return hex.EncodeToString(m.Sum(nil))
}

// IsFingerprint reports whether fp is a fingerprint's shape: 64 lowercase hexadecimal
// digits.
func IsFingerprint(fp string) bool {
	if len(fp) != 2*sha256.Size {
		return false
	}

	for _, c := range fp {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// Encode is a key file's contents: the header, the deployment, the id, the key and
// its fingerprint.
func Encode(deployment, id string, k Key) ([]byte, error) {
	if err := CheckID(id); err != nil {
		return nil, err
	}

	if CheckID(deployment) != nil {
		return nil, errors.New("sealing: a key file names its deployment by its 32-digit identity")
	}

	if k.zero() {
		return nil, errors.New("sealing: a zero key is no key")
	}

	return []byte(fileHeader + "\n" + deployment + "\n" + id + "\n" + hex.EncodeToString(k.bytes()) + "\n" +
		Fingerprint(deployment, id, k) + "\n"), nil
}

// Decode reads a key file's contents, held to the deployment and the id the reader
// asked for and to the fingerprint the file carries. Nothing of the contents is
// quoted in an error.
func Decode(body []byte, deployment, id string) (Key, error) {
	lines := strings.Split(string(body), "\n")
	if len(lines) != 6 || lines[0] != fileHeader || lines[5] != "" {
		return Key{}, errors.New("sealing: the key file is not one billet wrote")
	}

	if lines[1] != deployment {
		return Key{}, ErrNotThisDeployment
	}

	if lines[2] != id {
		return Key{}, fmt.Errorf("%w: the key file holds another key than its name says", ErrKeyMismatch)
	}

	raw, err := hex.DecodeString(lines[3])
	if err != nil || len(raw) != KeyLen || strings.ToLower(lines[3]) != lines[3] {
		return Key{}, errors.New("sealing: the key file's key is not 32 bytes of lowercase hexadecimal")
	}

	k := keyFrom(raw)

	if k.zero() {
		return Key{}, errors.New("sealing: the key file holds a zero key")
	}

	if !hmac.Equal([]byte(lines[4]), []byte(Fingerprint(deployment, id, k))) {
		return Key{}, fmt.Errorf("%w: its fingerprint is not its key's, so the file is damaged", ErrKeyMismatch)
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
		return fmt.Errorf("sealing: install key %s: %w", id, err)
	}

	return nil
}

// EnsureDir creates dir mode 0700 and commits the entries that name it, and refuses
// one that is a link, is not a directory, or that another account could reach.
func EnsureDir(inst durablefile.Installer, dir string) error {
	if err := inst.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("sealing: create %s: %w", dir, err)
	}

	return checkDir(dir)
}

// checkDir holds dir to a directory, not a link, that only its owner reaches.
func checkDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("sealing: examine %s: %w", dir, err)
	}

	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("sealing: %s is a link; the keys' directory is named directly", dir)
	case !info.IsDir():
		return fmt.Errorf("sealing: %s is not a directory", dir)
	case info.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("sealing: %s is mode %o; the keys' directory is its owner's alone (0700)", dir,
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
//
// THROUGH REAL DIRECTORIES ONLY: a directory that is absent proves the key absent,
// and one that is a link or not a directory is an error, never absence, because a
// link there could point anywhere and a dangling one says nothing about the key.
func readFile(dir, deployment, id string) (Key, []byte, error) {
	if err := CheckID(id); err != nil {
		return Key{}, nil, err
	}

	for _, d := range []string{dir, filepath.Join(dir, RetiredName)} {
		present, err := realDir(d)
		if err != nil {
			return Key{}, nil, err
		}

		if !present {
			continue
		}

		k, body, err := readOne(filepath.Join(d, FileName(id)), deployment, id)
		if !errors.Is(err, fs.ErrNotExist) {
			return k, body, err
		}
	}

	return Key{}, nil, fmt.Errorf("%w: key %s", ErrKeyAbsent, id)
}

// realDir reports whether dir is a directory, not a link, that only its owner
// reaches, refusing anything else that is there; an absent dir is answered false.
func realDir(dir string) (bool, error) {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err := checkDir(dir); err != nil {
		return false, err
	}

	return true, nil
}

func readOne(path, deployment, id string) (Key, []byte, error) {
	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		// THE NOT-THERE CASE ALONE IS ABSENCE; every other failure says so, wrapped
		// as itself.
		return Key{}, nil, fmt.Errorf("sealing: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	if info.Mode().Perm()&0o077 != 0 || info.Mode().Perm()&0o400 == 0 {
		return Key{}, nil, fmt.Errorf("sealing: %s is mode %o; a key file is its owner's alone, and readable "+
			"by it (0600)", path, info.Mode().Perm())
	}

	body, err := regularfile.ReadAllLimited(f, path, maxKeyFile)
	if err != nil {
		return Key{}, nil, fmt.Errorf("sealing: read %s: %w", path, err)
	}

	k, err := Decode(body, deployment, id)
	if err != nil {
		return Key{}, nil, fmt.Errorf("%s: %w", path, err)
	}

	return k, body, nil
}

// Retire moves a key's file into dir's retired keys, which it creates mode 0700, and
// commits both directories. It never deletes: a ledger put back over itself can name
// a key a later rotation retired. A key already retired is no error. Whichever name
// holds it, the file is held to fingerprint, the ledger's record of the key, before
// anything is linked or removed, and both directories are real ones: a link where one
// should be is refused, never followed.
func Retire(inst durablefile.Installer, dir, deployment, id, fingerprint string) error {
	if err := CheckID(id); err != nil {
		return err
	}

	if present, err := realDir(dir); err != nil || !present {
		if err == nil {
			err = fmt.Errorf("%w: key %s: no key directory is here", ErrKeyAbsent, id)
		}

		return err
	}

	// THE RETIRED DIRECTORY IS MADE ONLY TO MOVE A KEY INTO IT, below: a refused or
	// absent key leaves nothing new behind, a root-owned directory least of all.
	retired := filepath.Join(dir, RetiredName)
	if _, err := realDir(retired); err != nil {
		return err
	}

	recorded := func(path string) error {
		k, _, err := readOne(path, deployment, id)
		if err != nil {
			return err
		}

		if !hmac.Equal([]byte(Fingerprint(deployment, id, k)), []byte(fingerprint)) {
			return fmt.Errorf("%w: key %s", ErrKeyMismatch, id)
		}

		return nil
	}

	from, to := filepath.Join(dir, FileName(id)), filepath.Join(retired, FileName(id))

	fromInfo, fromErr := os.Lstat(from)
	toInfo, toErr := os.Lstat(to)

	switch {
	case fromErr != nil && !errors.Is(fromErr, fs.ErrNotExist):
		return fmt.Errorf("sealing: examine key %s: %w", id, fromErr)
	case toErr != nil && !errors.Is(toErr, fs.ErrNotExist):
		return fmt.Errorf("sealing: examine retired key %s: %w", id, toErr)
	case fromErr != nil && toErr != nil:
		return fmt.Errorf("%w: key %s is neither current nor retired here", ErrKeyAbsent, id)
	case fromErr != nil:
		// ALREADY RETIRED, and proved so by reading it as the key the ledger recorded,
		// not by finding a name.
		if err := recorded(to); err != nil {
			return fmt.Errorf("sealing: the retired key %s is not the key the ledger recorded: %w", id, err)
		}

		return inst.SyncDirectory(retired)
	case !fromInfo.Mode().IsRegular():
		return fmt.Errorf("sealing: key %s's current name is not a regular file; nothing is moved", id)
	case toErr == nil && !os.SameFile(fromInfo, toInfo):
		return fmt.Errorf("sealing: key %s is both current and retired as two different files; neither is "+
			"moved", id)
	}

	if err := recorded(from); err != nil {
		return fmt.Errorf("sealing: key %s is not the key the ledger recorded, and is not moved: %w", id, err)
	}

	// A RETIREMENT CUT SHORT after its link has both names on the one file, so the link
	// is only committed again and the current name goes, as the first run meant.
	// Otherwise A HARD LINK, NOT A RENAME, so nothing is replaced and the key is never
	// without a name: the link is made and committed before the old name goes.
	if toErr == nil {
		if err := inst.SyncDirectory(retired); err != nil {
			return fmt.Errorf("sealing: commit the retired key %s: %w", id, err)
		}
	} else {
		if err := EnsureDir(inst, retired); err != nil {
			return err
		}

		if err := os.Link(from, to); err != nil {
			return fmt.Errorf("sealing: retire key %s: %w", id, err)
		}

		if err := inst.SyncDirectory(retired); err != nil {
			return fmt.Errorf("sealing: commit the retired key %s: %w", id, err)
		}
	}

	if err := os.Remove(from); err != nil {
		return fmt.Errorf("sealing: remove key %s's current name: %w", id, err)
	}

	return inst.SyncDirectory(dir)
}

// Present is the ids of the key files in dir and in its retired keys, each sorted:
// what `billet sealing key status` compares with the ledger's registry.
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
	// THROUGH A REAL DIRECTORY, as a read is: a link or a dangling one is no empty
	// directory.
	if present, err := realDir(dir); err != nil || !present {
		return nil, err
	}

	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("sealing: list %s: %w", dir, err)
	}

	var ids []string

	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), fileSuffix); ok && CheckID(id) == nil && e.Type().IsRegular() {
			ids = append(ids, id)
		}
	}

	return ids, nil
}

// dataKeyAD is a wrapped data key's associated data: the deployment and its place,
// each a named field, so the same binding can travel as a key-management service's
// encryption context.
func dataKeyAD(deployment string, p DataKeyPlace) []byte {
	return fields("billet-sealed-dek/1", "deployment", deployment, "domain", string(p.Domain), "owner", p.Owner,
		"data_key", p.DataKeyID, "key", p.KeyID)
}

// valueAD is a sealed value's associated data: the deployment, its domain and owner,
// its data key, and the caller's fields, each named, in order.
func valueAD(deployment string, p ValuePlace) []byte {
	all := make([]string, 0, 9+2*len(p.Fields))
	all = append(all, "billet-sealed-value/1", "deployment", deployment, "domain", string(p.Domain), "owner", p.Owner,
		"data_key", p.DataKeyID)

	for _, f := range p.Fields {
		all = append(all, "field:"+f.Name, f.Value)
	}

	return fields(all...)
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
		return nil, errors.New("sealing: a zero key seals nothing")
	}

	block, err := aes.NewCipher(k.bytes())
	if err != nil {
		return nil, fmt.Errorf("sealing: %w", err)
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
		return nil, fmt.Errorf("%w: the ciphertext is not base64", ErrMalformed)
	}

	plain, err := a.Open(nil, nil, raw, ad)
	if err != nil {
		return nil, ErrWrongKey
	}

	return plain, nil
}

// WrapDataKey wraps a data key under a key-encryption key, for the deployment and
// the place it names.
func WrapDataKey(kek Key, deployment string, place DataKeyPlace, dek Key) (string, error) {
	if err := CheckPlace(place.Domain, place.Owner); err != nil {
		return "", err
	}

	if dek.zero() {
		return "", errors.New("sealing: a zero data key is no key")
	}

	return seal(kek, dataKeyAD(deployment, place), dek.bytes())
}

// UnwrapDataKey opens a wrapped data key, refusing one wrapped for another place or
// another deployment.
func UnwrapDataKey(kek Key, deployment string, place DataKeyPlace, wrapped string) (Key, error) {
	if err := CheckPlace(place.Domain, place.Owner); err != nil {
		return Key{}, err
	}

	raw, err := open(kek, dataKeyAD(deployment, place), wrapped)
	if err != nil {
		return Key{}, err
	}

	if len(raw) != KeyLen {
		return Key{}, fmt.Errorf("%w: a wrapped data key is not 32 bytes", ErrMalformed)
	}

	return keyFrom(raw), nil
}

// SealValue seals a value under a data key, for the deployment and the place it
// names.
func SealValue(dek Key, deployment string, place ValuePlace, v Value) (string,
	error,
) {
	if err := CheckPlace(place.Domain, place.Owner); err != nil {
		return "", err
	}

	return seal(dek, valueAD(deployment, place), v.Reveal())
}

// OpenValue opens a sealed value, refusing one sealed for another place or another
// deployment.
func OpenValue(dek Key, deployment string, place ValuePlace, sealed string) (Value,
	error,
) {
	if err := CheckPlace(place.Domain, place.Owner); err != nil {
		return Value{}, err
	}

	raw, err := open(dek, valueAD(deployment, place), sealed)
	if err != nil {
		return Value{}, err
	}

	return NewValue(raw), nil
}

// Fingerprints answers the fingerprint the ledger recorded for a key's id
// (Fingerprint): what a ring holds every key file to before it uses the key.
type Fingerprints func(id string) (string, error)

// KeyService is a key-management service holding key-encryption keys billet never
// sees (the AWS KMS provider), each named by its reference there. binding is a data
// key's place as named fields (the service binds it as its encryption context), and
// wrapped is the service's ciphertext as text. Every call may reach a network, so none
// is made inside a ledger transaction.
type KeyService interface {
	// NewDataKey asks the service for a new data key under ref, bound to binding, and
	// answers it and its wrapping.
	NewDataKey(ctx context.Context, ref string, binding map[string]string) (Key, string, error)
	// Wrap wraps dek under ref, bound to binding.
	Wrap(ctx context.Context, ref string, dek Key, binding map[string]string) (string, error)
	// Unwrap opens a data key wrapped under ref for binding.
	Unwrap(ctx context.Context, ref, wrapped string, binding map[string]string) (Key, error)
}

// Locator answers where a key-encryption key is held: in a key service, by its
// reference there (remote), or in a file under the identity directory. A key's place
// never changes, so a ring asks once.
type Locator func(id string) (ref string, remote bool, err error)

// Ring is the key-encryption keys one process holds, read from an identity
// directory's key files when first asked for.
//
// IT READS AGAIN WHEN ASKED FOR A KEY IT DOES NOT HOLD, because another process (an
// operator's mint, rotation or import) writes keys while the control plane runs, and
// a ring that loaded once would refuse every value sealed under them until a restart.
// A read is an observer's: it takes no lock and creates nothing.
//
// A HANDLE ON ONE STATE, so every rendering sits on a value receiver and even a
// copied ring renders where it reads and never a key.
type Ring struct{ *ringState }

type ringState struct {
	deployment string
	dir        string
	// expect is the ledger's fingerprint of each key; nil holds a key file to its
	// own fingerprint alone.
	expect Fingerprints

	mu   sync.Mutex
	keys map[string]Key
	// stated are fingerprints the caller gave for keys it wrote and the ledger does
	// not name yet: a rotation's new key, inside the transaction that names it.
	stated map[string]string
	// refused, when set, is the answer to every key asked of the ring, before any
	// file is read and whatever fingerprint was stated.
	refused error

	// service holds the keys the ledger records in a key-management service, found by
	// locate; with no locate, every key is a file.
	service KeyService
	locate  Locator
	located map[string]location
}

// location is where a key is held, as its locator answered.
type location struct {
	ref    string
	remote bool
}

// NewRing is the ring of the keys under identityDir, for deployment, holding each
// key file to the fingerprint expect answers for its id. With a nil expect, only a key
// whose fingerprint was stated (Expect) is held: nothing is held to itself alone.
func NewRing(identityDir, deployment string, expect Fingerprints) Ring {
	return Ring{&ringState{deployment: deployment, dir: Dir(identityDir), expect: expect, keys: map[string]Key{},
		stated: map[string]string{}, located: map[string]location{}}}
}

// WithService gives the ring the key-management service that holds the keys locate
// says are remote. A key file the ring would refuse (NewRefusedRing) stays refused;
// a remote key is not a file, and is the service's to answer.
func (r Ring) WithService(service KeyService, locate Locator) Ring {
	// A TYPED NIL IS NO SERVICE: it satisfies the interface and panics on use.
	if v := reflect.ValueOf(service); service != nil {
		switch v.Kind() {
		case reflect.Pointer, reflect.Func, reflect.Map, reflect.Slice, reflect.Chan, reflect.Interface:
			if v.IsNil() {
				service = nil
			}
		default:
		}
	}

	r.mu.Lock()
	r.service, r.locate = service, locate
	r.mu.Unlock()

	return r
}

// ExpectRemote states that a key this process is naming, which the ledger does not
// name yet, is held in the ring's service under ref: a rotation's new key, inside the
// transaction that names it, as Expect states a new key file's fingerprint.
func (r Ring) ExpectRemote(id, ref string) {
	r.mu.Lock()
	r.located[id] = location{ref: ref, remote: true}
	r.mu.Unlock()
}

// where is where a key is held: a file unless the ring was given a locator that says
// otherwise, and the service the location was checked against, which is the one its
// caller asks: never the ring's service read again after the check.
func (r Ring) where(id string) (location, KeyService, error) {
	r.mu.Lock()
	at, ok := r.located[id]
	locate, service := r.locate, r.service
	r.mu.Unlock()

	if ok || locate == nil {
		if err := servable(id, at, service); err != nil {
			return location{}, nil, err
		}

		return at, service, nil
	}

	ref, remote, err := locate(id)
	if err != nil {
		return location{}, nil, fmt.Errorf("sealing: where key %s is held: %w", id, err)
	}

	at = location{ref: ref, remote: remote}

	if err := servable(id, at, service); err != nil {
		return location{}, nil, err
	}

	r.mu.Lock()
	r.located[id] = at
	r.mu.Unlock()

	return at, service, nil
}

// servable refuses a remote location this ring cannot ask: one with no reference, or
// on a ring given no service. It is the one rule for a location stated, cached or
// located.
func servable(id string, at location, service KeyService) error {
	if at.remote && (at.ref == "" || service == nil) {
		return fmt.Errorf("%w: key %s is held in a key-management service this ring was not given", ErrKeyAbsent, id)
	}

	return nil
}

// NewRefusedRing is a ring that holds no key: every key asked of it is answered with
// why, before any file is read and whatever fingerprint Expect states.
func NewRefusedRing(identityDir, deployment string, why error) Ring {
	if why == nil {
		why = errors.New("sealing: this ring holds no key")
	}

	r := NewRing(identityDir, deployment, nil)
	r.refused = why

	return r
}

// Expect states the fingerprint of a key this process wrote and the ledger does not
// name yet, which the ring holds its file to in place of the ledger's: a key file,
// whatever the locator would say of an id the ledger does not name.
func (r Ring) Expect(id, fingerprint string) {
	r.mu.Lock()
	r.stated[id] = fingerprint
	r.located[id] = location{}
	r.mu.Unlock()
}

// Deployment is the deployment the ring opens keys for.
func (r Ring) Deployment() string { return r.deployment }

// Dir is where the ring reads keys from.
func (r Ring) Dir() string { return r.dir }

// Key answers a key-encryption key by its id: one it holds, or one it reads now and
// holds once its file is proved the key the ledger recorded.
func (r Ring) Key(id string) (Key, error) {
	r.mu.Lock()
	k, ok := r.keys[id]
	r.mu.Unlock()

	if ok {
		return k, nil
	}

	k, err := r.read(id)
	if err != nil {
		return Key{}, err
	}

	r.mu.Lock()
	r.keys[id] = k
	r.mu.Unlock()

	return k, nil
}

// read reads a key's file and holds it to the ledger's fingerprint.
func (r Ring) read(id string) (Key, error) {
	if r.refused != nil {
		return Key{}, r.refused
	}

	k, err := Read(r.dir, r.deployment, id)
	if err != nil {
		return Key{}, err
	}

	r.mu.Lock()
	want, stated := r.stated[id]
	r.mu.Unlock()

	if !stated {
		// NO PROOF, NO KEY: a ring given no ledger to ask and no stated fingerprint
		// would hold a file only to itself, which another key under the id satisfies.
		if r.expect == nil {
			return Key{}, fmt.Errorf("%w: key %s: no fingerprint was recorded or stated to hold its file to",
				ErrKeyMismatch, id)
		}

		if want, err = r.expect(id); err != nil {
			return Key{}, fmt.Errorf("sealing: read the ledger's fingerprint of key %s: %w", id, err)
		}
	}

	if !hmac.Equal([]byte(want), []byte(Fingerprint(r.deployment, id, k))) {
		return Key{}, fmt.Errorf("%w: key %s", ErrKeyMismatch, id)
	}

	return k, nil
}

// WrapNewDataKey draws a data key and wraps it under the key-encryption key the
// place names, for the ring's deployment.
//
// A LOCAL KEY'S FILE IS READ AGAIN, never answered from what the ring holds: a new
// data key is wrapped only under a key whose file is here now, so nothing new is
// sealed under a key whose only copy went while the ring held it. A key in a service
// is asked for a new data key, which it binds to the place.
func (r Ring) WrapNewDataKey(ctx context.Context, place DataKeyPlace) (string, error) {
	if err := CheckPlace(place.Domain, place.Owner); err != nil {
		return "", err
	}

	at, service, err := r.where(place.KeyID)
	if err != nil {
		return "", err
	}

	if at.remote {
		_, wrapped, err := service.NewDataKey(ctx, at.ref, dataKeyBinding(r.deployment, place))

		return wrapped, err
	}

	kek, err := r.read(place.KeyID)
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
// key-encryption key toKeyID, which is all a rotation changes, between a file and a
// service either way. A new local key's file is read again, as WrapNewDataKey's is.
func (r Ring) RewrapDataKey(ctx context.Context, place DataKeyPlace, wrapped, toKeyID string) (string, error) {
	dek, err := r.dataKey(ctx, place, wrapped)
	if err != nil {
		return "", err
	}

	to := place
	to.KeyID = toKeyID

	return r.wrap(ctx, to, dek)
}

// wrap wraps dek under the key place names: through its service, or under its file
// read again.
func (r Ring) wrap(ctx context.Context, place DataKeyPlace, dek Key) (string, error) {
	at, service, err := r.where(place.KeyID)
	if err != nil {
		return "", err
	}

	if at.remote {
		return service.Wrap(ctx, at.ref, dek, dataKeyBinding(r.deployment, place))
	}

	kek, err := r.read(place.KeyID)
	if err != nil {
		return "", err
	}

	return WrapDataKey(kek, r.deployment, place, dek)
}

// SealValue seals v under the data key wrapped for dataKey, for the place.
//
// A LOCAL KEY'S FILE IS READ AGAIN, as WrapNewDataKey's is: a new value is sealed only
// under a key whose file is here now and is the key the ledger recorded, never under
// one the ring held after its only copy went. A key in a service is asked every time.
func (r Ring) SealValue(ctx context.Context, dataKey DataKeyPlace, wrapped string, place ValuePlace,
	v Value,
) (string, error) {
	if !sameOwner(place, dataKey) {
		return "", errors.New("sealing: a value is sealed only under its own owner's data key")
	}

	dek, err := r.sealingKey(ctx, dataKey, wrapped)
	if err != nil {
		return "", err
	}

	return SealValue(dek, r.deployment, place, v)
}

// sealingKey is the data key wrapped for dataKey, to seal something new under: a local
// key's file read again rather than answered from what the ring holds, and a key in a
// service asked.
func (r Ring) sealingKey(ctx context.Context, dataKey DataKeyPlace, wrapped string) (Key, error) {
	at, service, err := r.where(dataKey.KeyID)
	if err != nil {
		return Key{}, err
	}

	if at.remote {
		return service.Unwrap(ctx, at.ref, wrapped, dataKeyBinding(r.deployment, dataKey))
	}

	kek, err := r.read(dataKey.KeyID)
	if err != nil {
		return Key{}, err
	}

	return UnwrapDataKey(kek, r.deployment, dataKey, wrapped)
}

// OpenValue opens a value sealed under the data key wrapped for dataKey, for the
// place. A data key a service wraps is opened by the service every time, never from a
// copy this process kept, so a key the service no longer opens opens nothing here at
// once.
func (r Ring) OpenValue(ctx context.Context, dataKey DataKeyPlace, wrapped string, place ValuePlace,
	sealed string,
) (Value, error) {
	if !sameOwner(place, dataKey) {
		return Value{}, ErrWrongKey
	}

	dek, err := r.dataKey(ctx, dataKey, wrapped)
	if err != nil {
		return Value{}, err
	}

	return OpenValue(dek, r.deployment, place, sealed)
}

// OpenValues opens every value sealed under the data key wrapped for dataKey, each for
// its place, the key unwrapped once for the call: a set of many values under one key asks
// a service once, never once a value. Nothing of the key is kept past the call, so a key
// the service no longer opens opens nothing at the next. An error is the key's, and
// opens none; otherwise each value's own error stands beside it, nil for one opened.
func (r Ring) OpenValues(ctx context.Context, dataKey DataKeyPlace, wrapped string, places []ValuePlace,
	sealed []string,
) ([]Value, []error, error) {
	if len(places) != len(sealed) {
		return nil, nil, errors.New("sealing: a place for every sealed value")
	}

	dek, err := r.dataKey(ctx, dataKey, wrapped)
	if err != nil {
		return nil, nil, err
	}

	values, errs := make([]Value, len(places)), make([]error, len(places))

	for i := range places {
		if !sameOwner(places[i], dataKey) {
			errs[i] = ErrWrongKey

			continue
		}

		values[i], errs[i] = OpenValue(dek, r.deployment, places[i], sealed[i])
	}

	return values, errs, nil
}

// sameOwner reports whether a value's place is its data key's: the same key, domain
// and owner.
func sameOwner(place ValuePlace, dataKey DataKeyPlace) bool {
	return place.DataKeyID == dataKey.DataKeyID && place.Domain == dataKey.Domain && place.Owner == dataKey.Owner
}

// DataKey is the data key wrapped answers, unwrapped, for a feature whose sealing is done
// where no key-encryption key is held: a workspace's node, which seals its suspension's
// memory and state as they are written and opens them for a resume (#514). The key leaves
// this process only as the node wire's redacted credential, for one command, and a
// caller holds it no longer than that.
func (r Ring) DataKey(ctx context.Context, place DataKeyPlace, wrapped string) (Key, error) {
	return r.dataKey(ctx, place, wrapped)
}

func (r Ring) dataKey(ctx context.Context, place DataKeyPlace, wrapped string) (Key, error) {
	at, service, err := r.where(place.KeyID)
	if err != nil {
		return Key{}, err
	}

	if at.remote {
		return service.Unwrap(ctx, at.ref, wrapped, dataKeyBinding(r.deployment, place))
	}

	kek, err := r.Key(place.KeyID)
	if err != nil {
		return Key{}, err
	}

	return UnwrapDataKey(kek, r.deployment, place, wrapped)
}

// dataKeyBinding is a data key's place as named fields, the same fields its local
// wrapping binds (dataKeyAD), for a service to bind as its encryption context: names
// and ids, none of them secret, because a service may log it in the clear.
func dataKeyBinding(deployment string, p DataKeyPlace) map[string]string {
	return map[string]string{
		"billet": "sealed-dek/1", "deployment": deployment, "domain": string(p.Domain), "owner": p.Owner,
		"data_key": p.DataKeyID, "key": p.KeyID,
	}
}

// String names the ring by where it reads, never by a key.
func (r Ring) String() string {
	if r.ringState == nil {
		return "sealing.Ring{}"
	}

	return "sealing.Ring{" + r.dir + "}"
}

// GoString covers %#v, which would otherwise print the state.
func (r Ring) GoString() string { return r.String() }

// Format covers every other verb.
func (r Ring) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(f, r.String())
}

// MarshalJSON renders where it reads, never a key.
func (r Ring) MarshalJSON() ([]byte, error) { return json.Marshal(r.String()) }

// LogValue is the slog-safe rendering.
func (r Ring) LogValue() slog.Value { return slog.StringValue(r.String()) }
