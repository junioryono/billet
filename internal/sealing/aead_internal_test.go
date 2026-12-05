package sealing

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// operatingPage is the page an operator's data policy reads the encryption from.
var operatingPage = filepath.Join("..", "..", "docs", "operating", "sealing.md")

// TestTheSealingAEADIsTheOneTheOperatingPageStates holds the encryption billet seals with
// to what docs/operating/sealing.md says it is: a deployment's data policy is checked
// against that page, so a parameter changed in one and not the other is a false
// statement to whoever relies on it.
func TestTheSealingAEADIsTheOneTheOperatingPageStates(t *testing.T) {
	t.Parallel()

	if KeyLen != 32 {
		t.Errorf("KeyLen = %d, want 32 (AES-256)", KeyLen)
	}

	k, err := NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}

	a, err := aead(k)
	if err != nil {
		t.Fatalf("aead: %v", err)
	}

	// A RANDOM 96-BIT NONCE IN FRONT AND A 128-BIT TAG: the sealed bytes of n bytes are
	// exactly 12 + n + 16 long, and no nonce is taken from the caller.
	if a.NonceSize() != 0 || a.Overhead() != 12+16 {
		t.Errorf("the value AEAD takes a nonce of %d bytes and adds %d, want 0 (its own) and 28 (96-bit nonce, "+
			"128-bit tag)", a.NonceSize(), a.Overhead())
	}

	const n = 100

	plain := make([]byte, n)
	if _, err := rand.Read(plain); err != nil {
		t.Fatalf("draw a value: %v", err)
	}

	place := ValuePlace{Domain: DomainBrowserContexts, Owner: "owner", DataKeyID: strings.Repeat("a", 32)}

	sealed, err := SealValue(k, "deployment", place, NewValue(plain))
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}

	raw, err := base64.StdEncoding.Strict().DecodeString(sealed)
	if err != nil {
		t.Fatalf("a sealed value is not standard base64: %v", err)
	}

	if len(raw) != 12+n+16 {
		t.Errorf("a sealed value of %d bytes is %d bytes, want %d", n, len(raw), 12+n+16)
	}

	// THE STREAM'S LAYOUT.
	if streamMagic != "billet-sealed-stream/1" || streamSalt != 32 || streamPrefix != 7 ||
		streamHeader != len(streamMagic)+32+7 || StreamSegment != 64<<10 {
		t.Errorf("the stream is %q, a %d-byte salt, a %d-byte prefix and %d-byte segments; the page says "+
			"billet-sealed-stream/1, 32, 7 and 64 KiB", streamMagic, streamSalt, streamPrefix, StreamSegment)
	}

	nonce := segmentNonce(make([]byte, streamPrefix), 0x01020304, true)
	if want := []byte{0, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4, 1}; !bytes.Equal(nonce, want) {
		t.Errorf("a segment's nonce is %x, want the prefix, the index big-endian and the last byte: %x", nonce, want)
	}

	// THE BINDINGS' NAMES.
	dek := DataKeyPlace{Domain: DomainWorkspaceSecrets, Owner: "o", DataKeyID: "k", KeyID: "e"}
	if ad := dataKeyAD("d", dek); !bytes.HasPrefix(ad, fields("billet-sealed-dek/1", "deployment", "d")) {
		t.Errorf("a wrapped data key's associated data does not begin billet-sealed-dek/1, the deployment")
	}

	if ad := valueAD("d", place); !bytes.HasPrefix(ad, fields("billet-sealed-value/1", "deployment", "d")) {
		t.Errorf("a value's associated data does not begin billet-sealed-value/1, the deployment")
	}

	m := Fingerprint("d", "i", k)
	if len(m) != 64 {
		t.Errorf("a fingerprint is %d hex digits, want 64 (HMAC-SHA256)", len(m))
	}

	page, err := os.ReadFile(operatingPage)
	if err != nil {
		t.Fatalf("read the operating page: %v", err)
	}

	// EVERY PARAMETER THE PAGE STATES, as it states it.
	for _, says := range []string{
		"**AES-256-GCM**",
		"AES-256-GCM with a 256-bit key, a fresh random 96-bit nonce for every seal (carried in front of the " +
			"ciphertext) and a 128-bit tag",
		"`billet-sealed-value/1`, the deployment, the domain, the owner, the data key's id",
		"each written as its length (an unsigned varint) and then its bytes",
		"**A data key** is 256 bits from the operating system's random source",
		"`billet-sealed-dek/1`, the deployment, the domain, the owner, the data key's id and the key-encryption " +
			"key's id",
		"`GenerateDataKey`, `KeySpec` `AES_256`",
		"`billet-sealed-stream/1`, a 32-byte random salt and a 7-byte random nonce prefix",
		"HKDF-SHA256 from the data key, the salt and the value's associated data",
		"segments of at most 64 KiB, each AES-256-GCM under the subkey with a 128-bit tag, its 96-bit nonce the " +
			"prefix, the segment's index (4 bytes, big-endian) and a byte that says whether it is the last, and its " +
			"associated data the header",
		"HMAC-SHA256 under the key itself of `billet-sealing-key-fingerprint/1`, the deployment and the key's id",
	} {
		if !bytes.Contains(page, []byte(says)) {
			t.Errorf("docs/operating/sealing.md no longer says %q", says)
		}
	}
}
