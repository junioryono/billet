package sshattach

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"golang.org/x/crypto/ssh"
)

// HostKey is the gateway's SSH host key: what a user's client pins, and what every job's
// log names by its fingerprint. IT IS A PRIVATE KEY, so every rendering of it says only
// its fingerprint, on a value receiver, whichever of fmt, encoding/json or slog asks.
type HostKey struct {
	signer ssh.Signer
}

// NewHostKeyPEM makes an ed25519 host key, as PKCS#8 PEM.
func NewHostKeyPEM() ([]byte, error) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("sshattach: make a host key: %w", err)
	}

	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return nil, fmt.Errorf("sshattach: encode a host key: %w", err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// ParseHostKey reads a host key: PKCS#8, OpenSSH or any other PEM form the SSH library
// reads, and refuses one protected by a passphrase, which a service cannot type. NOTHING
// OF THE BYTES IS QUOTED in the error.
func ParseHostKey(raw []byte) (HostKey, error) {
	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		if missing, ok := errors.AsType[*ssh.PassphraseMissingError](err); ok && missing != nil {
			return HostKey{}, errors.New("sshattach: the host key is protected by a passphrase")
		}

		return HostKey{}, errors.New("sshattach: the host key is not a private key this gateway can read")
	}

	return HostKey{signer: signer}, nil
}

// Fingerprint is the host key's SHA256 fingerprint as OpenSSH prints it, empty for none.
func (k HostKey) Fingerprint() string {
	if k.signer == nil {
		return ""
	}

	return ssh.FingerprintSHA256(k.signer.PublicKey())
}

func (k HostKey) redacted() string { return "[redacted ssh host key " + k.Fingerprint() + "]" }

// String says only the fingerprint.
func (k HostKey) String() string { return k.redacted() }

// GoString says only the fingerprint.
func (k HostKey) GoString() string { return k.redacted() }

// Format says only the fingerprint, whatever the verb.
func (k HostKey) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write to it is the caller's output problem.
	io.WriteString(f, k.redacted())
}

// MarshalJSON says only the fingerprint.
func (k HostKey) MarshalJSON() ([]byte, error) { return []byte(`"` + k.redacted() + `"`), nil }

// LogValue says only the fingerprint.
func (k HostKey) LogValue() slog.Value { return slog.StringValue(k.redacted()) }
