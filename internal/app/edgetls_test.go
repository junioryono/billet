package app

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// certFiles writes a self-signed certificate for name, and its key readable by its owner
// alone, and answers them as the configuration names them.
func certFiles(t *testing.T, name string) *config.EdgeTLSConfig {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		DNSNames: []string{name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")

	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	return &config.EdgeTLSConfig{CertFile: certFile, KeyFile: keyFile}
}

// A PREVIEW IS SERVED ITS WILDCARD CERTIFICATE BY SNI, AND EVERYTHING ELSE THE EDGE'S OWN.
func TestAPreviewIsServedItsCertificateByName(t *testing.T) {
	t.Parallel()

	e := &config.EdgeConfig{TLS: certFiles(t, "billet.example.com"),
		Previews: &config.EdgePreviewsConfig{Domain: "previews.example-preview.net",
			TLS: certFiles(t, "*.previews.example-preview.net")}}

	cfg, err := edgeTLS(e)
	if err != nil || cfg == nil || cfg.GetCertificate == nil {
		t.Fatalf("edgeTLS: %+v, %v", cfg, err)
	}

	for server, want := range map[string]string{
		"p3000-0123456789abcdef0123456789abcdef.previews.example-preview.net": "*.previews.example-preview.net",
		"P3000-0123456789ABCDEF0123456789ABCDEF.PREVIEWS.EXAMPLE-PREVIEW.NET": "*.previews.example-preview.net",
		"billet.example.com":                "billet.example.com",
		"":                                  "billet.example.com",
		"evil-previews.example-preview.net": "billet.example.com",
	} {
		cert, err := cfg.GetCertificate(&tls.ClientHelloInfo{ServerName: server})
		if err != nil {
			t.Fatalf("%q: %v", server, err)
		}

		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}

		if leaf.Subject.CommonName != want {
			t.Errorf("%q was served %q, want %q", server, leaf.Subject.CommonName, want)
		}
	}
}
