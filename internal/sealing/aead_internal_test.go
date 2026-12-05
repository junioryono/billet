package sealing

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// operatingPage is the page an operator's data policy reads the encryption from.
var operatingPage = filepath.Join("..", "..", "docs", "operating", "sealing.md")

// encoded is the associated data's encoding, written again here from the page's words
// rather than borrowed: each string's length as an unsigned varint, then its bytes.
func encoded(values ...string) []byte {
	var out []byte

	for _, v := range values {
		out = binary.AppendUvarint(out, uint64(len(v)))
		out = append(out, v...)
	}

	return out
}

// standardGCM is AES-256-GCM with a 96-bit nonce and a 128-bit tag, as the standard
// library makes it, under key.
func standardGCM(t *testing.T, key []byte) cipher.AEAD {
	t.Helper()

	if len(key) != 32 {
		t.Fatalf("a key of %d bytes, want 32 (AES-256)", len(key))
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes: %v", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("gcm: %v", err)
	}

	if gcm.NonceSize() != 12 || gcm.Overhead() != 16 {
		t.Fatalf("the standard GCM takes a %d-byte nonce and a %d-byte tag", gcm.NonceSize(), gcm.Overhead())
	}

	return gcm
}

// TestTheSealingAEADIsTheOneTheOperatingPageStates holds the encryption billet seals with
// to what docs/operating/sealing.md says it is, each construction opened again by the
// standard library from the page's description alone: a deployment's data policy is
// checked against that page, so a parameter changed in one and not the other is a false
// statement to whoever relies on it.
func TestTheSealingAEADIsTheOneTheOperatingPageStates(t *testing.T) {
	t.Parallel()

	dek, err := NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}

	const deployment = "0123456789abcdef0123456789abcdef"

	dataKeyID := strings.Repeat("a", 32)
	// AN OWNER LONGER THAN 127 BYTES, so its length is a varint of two bytes, as LEB128 writes
	// 200: 0xC8 (200's low seven bits with the high bit set), then 0x01.
	owner := strings.Repeat("o", 200)
	if got := encoded(owner)[:2]; !bytes.Equal(got, []byte{0xC8, 0x01}) {
		t.Fatalf("the test's own encoding writes 200 as %x, not LEB128's c801", got)
	}

	place := ValuePlace{Domain: DomainBrowserContexts, Owner: owner, DataKeyID: dataKeyID,
		Fields: []Field{{Name: "version", Value: "v1"}, {Name: "name", Value: "profile"}}}

	// THE VALUE'S ASSOCIATED DATA, whole: its format, then each binding as its name and its
	// value, the caller's fields named field:<name>.
	valueAD := encoded("billet-sealed-value/1", "deployment", deployment, "domain", "browser-contexts", "owner", owner,
		"data_key", dataKeyID, "field:version", "v1", "field:name", "profile")

	plain := make([]byte, 100)
	if _, err := rand.Read(plain); err != nil {
		t.Fatalf("draw a value: %v", err)
	}

	sealed, err := SealValue(dek, deployment, place, NewValue(plain))
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}

	raw, err := base64.StdEncoding.Strict().DecodeString(sealed)
	if err != nil {
		t.Fatalf("a sealed value is not standard base64: %v", err)
	}

	// A RANDOM 96-BIT NONCE IN FRONT, THEN THE CIPHERTEXT AND A 128-BIT TAG.
	if len(raw) != 12+len(plain)+16 {
		t.Fatalf("a sealed value of %d bytes is %d bytes, want %d", len(plain), len(raw), 12+len(plain)+16)
	}

	opened, err := standardGCM(t, dek.Reveal()).Open(nil, raw[:12], raw[12:], valueAD)
	if err != nil || !bytes.Equal(opened, plain) {
		t.Fatalf("a sealed value does not open as AES-256-GCM with the page's associated data: %v", err)
	}

	again, err := SealValue(dek, deployment, place, NewValue(plain))
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}

	if again == sealed {
		t.Error("two seals of one value under one key are equal: the nonce is not fresh")
	}

	// A WRAPPED DATA KEY: the same AES-256-GCM under the key-encryption key, its associated
	// data billet-sealed-dek/1 and its bindings.
	kek, err := NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}

	keyID := strings.Repeat("b", 32)
	dkPlace := DataKeyPlace{Domain: DomainWorkspaceSecrets, Owner: "repository:1", DataKeyID: dataKeyID, KeyID: keyID}

	wrapped, err := WrapDataKey(kek, deployment, dkPlace, dek)
	if err != nil {
		t.Fatalf("WrapDataKey: %v", err)
	}

	rawWrapped, err := base64.StdEncoding.Strict().DecodeString(wrapped)
	if err != nil {
		t.Fatalf("a wrapped key is not standard base64: %v", err)
	}

	dkAD := encoded("billet-sealed-dek/1", "deployment", deployment, "domain", "workspace-secrets", "owner",
		"repository:1", "data_key", dataKeyID, "key", keyID)

	unwrapped, err := standardGCM(t, kek.Reveal()).Open(nil, rawWrapped[:12], rawWrapped[12:], dkAD)
	if err != nil || !bytes.Equal(unwrapped, dek.Reveal()) {
		t.Fatalf("a wrapped data key does not open as AES-256-GCM with the page's associated data: %v", err)
	}

	// A KEY FILE'S FINGERPRINT: HMAC-SHA256 under the key of its format, the deployment and
	// the id.
	mac := hmac.New(sha256.New, kek.Reveal())
	mac.Write(encoded("billet-sealing-key-fingerprint/1", deployment, keyID))

	if got, want := Fingerprint(deployment, keyID, kek), hex.EncodeToString(mac.Sum(nil)); got != want {
		t.Errorf("a key's fingerprint is %s, want the page's HMAC-SHA256 %s", got, want)
	}

	// THE KMS ENCRYPTION CONTEXT the page names, exactly: its format, then the same bindings.
	binding := dataKeyBinding(deployment, dkPlace)
	if want := map[string]string{"billet": "sealed-dek/1", "deployment": deployment, "domain": "workspace-secrets",
		"owner": "repository:1", "data_key": dataKeyID, "key": keyID}; !maps.Equal(binding, want) {
		t.Errorf("a data key's KMS encryption context is %v, want the page's %v", binding, want)
	}

	// A STREAM, opened segment by segment by the page's construction alone.
	if StreamSegment != 65536 {
		t.Fatalf("a stream's segment carries %d bytes, not the page's 65,536", StreamSegment)
	}

	checkStream(t, dek, deployment, place, valueAD, 65536, 10)
	checkStream(t, dek, deployment, place, valueAD, 65536, 65536)

	page, err := os.ReadFile(operatingPage)
	if err != nil {
		t.Fatalf("read the operating page: %v", err)
	}

	// EVERY PARAMETER THE PAGE STATES, as it states it.
	for _, says := range []string{
		"**AES-256-GCM**",
		"AES-256-GCM with a 256-bit key, a fresh random 96-bit nonce for every seal (carried in front of the " +
			"ciphertext) and a 128-bit tag",
		"`billet-sealed-value/1`, then `deployment` and the deployment's id, `domain` and the domain, `owner` and " +
			"the owner, `data_key` and the data key's id, and for each field the feature binds the one string " +
			"`field:<name>` (its name after `field:`), then its value",
		"each string written as its length (an unsigned varint) and then its bytes",
		"The varint is LEB128: seven bits a byte, the least significant group first, the high bit set on every " +
			"byte but the last.",
		"Every segment but the last carries exactly 65,536 bytes of plaintext and the last 1 to 65,536, each " +
			"written as its ciphertext and its tag with nothing before it",
		"written as 64 lowercase hexadecimal digits",
		"bound as its encryption context to `billet` = `sealed-dek/1`, `deployment`, `domain`, `owner`, `data_key` " +
			"and `key`",
		"`billet-sealed-dek/1`, then `deployment`, `domain`, `owner`, `data_key` and `key`, each followed by its " +
			"value",
		"`GenerateDataKey`, `KeySpec` `AES_256`",
		"`billet-sealed-stream/1`, a 32-byte random salt and a 7-byte random nonce prefix",
		"HKDF-SHA256 with the data key as its input key material, the salt as its salt, and as its info the string " +
			"`billet-sealed-stream/1 subkey` followed by the value's associated data",
		"segments of at most 64 KiB, each AES-256-GCM under the subkey with a 128-bit tag, its 96-bit nonce the " +
			"prefix, the segment's index (4 bytes, big-endian, from 0) and a byte that is 1 for the last segment and 0 " +
			"otherwise, and its associated data the header",
		"HMAC-SHA256 under the key itself of `billet-sealing-key-fingerprint/1`, the deployment and the key's id",
	} {
		if !bytes.Contains(page, []byte(says)) {
			t.Errorf("docs/operating/sealing.md no longer says %q", says)
		}
	}
}

// checkStream seals a stream of two segments and opens it with the standard library from
// the page's construction: the header's salt and nonce prefix, the subkey from HKDF, and
// each segment's nonce and associated data.
func checkStream(t *testing.T, dek Key, deployment string, place ValuePlace, valueAD []byte, sizes ...int) {
	t.Helper()

	total := 0
	for _, n := range sizes {
		total += n
	}

	plain := make([]byte, total)
	if _, err := rand.Read(plain); err != nil {
		t.Fatalf("draw a stream: %v", err)
	}

	var sealed bytes.Buffer

	w, err := SealStream(dek, deployment, place, &sealed)
	if err != nil {
		t.Fatalf("SealStream: %v", err)
	}

	if _, err := w.Write(plain); err != nil {
		t.Fatalf("write the stream: %v", err)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("close the stream: %v", err)
	}

	const magic = "billet-sealed-stream/1"

	b := sealed.Bytes()
	if len(b) < len(magic)+32+7 || string(b[:len(magic)]) != magic {
		t.Fatalf("the stream does not begin with %q", magic)
	}

	header := b[:len(magic)+32+7]
	salt, prefix := header[len(magic):len(magic)+32], header[len(magic)+32:]

	subkey, err := hkdf.Key(sha256.New, dek.Reveal(), salt, "billet-sealed-stream/1 subkey"+string(valueAD), 32)
	if err != nil {
		t.Fatalf("hkdf: %v", err)
	}

	gcm := standardGCM(t, subkey)
	rest := b[len(header):]

	var got []byte

	for index, size := range sizes {
		last := byte(0)
		if index == len(sizes)-1 {
			last = 1
		}

		nonce := append(append(bytes.Clone(prefix), binary.BigEndian.AppendUint32(nil, uint32(index))...), last)

		if len(rest) < size+16 {
			t.Fatalf("segment %d is cut short", index)
		}

		segment, err := gcm.Open(nil, nonce, rest[:size+16], header)
		if err != nil {
			t.Fatalf("segment %d does not open by the page's construction: %v", index, err)
		}

		got, rest = append(got, segment...), rest[size+16:]
	}

	if len(rest) != 0 || !bytes.Equal(got, plain) {
		t.Fatalf("the stream opened as %d bytes with %d left over, want the %d written", len(got), len(rest), len(plain))
	}
}
