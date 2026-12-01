package host

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// wildcardCert writes a self-signed certificate for names and answers its path.
func wildcardCert(t *testing.T, names ...string) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: names[0]},
		DNSNames: names, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "previews.crt")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// CHECK SAYS WHETHER THE PREVIEWS' CERTIFICATE SERVES EVERY PREVIEW HOST, AND WHETHER THEIR
// DOMAIN IS ITS OWN SITE: a wildcard for the domain serves, any other name warns, and a
// domain off the Public Suffix List warns.
func TestCheckReportsThePreviewsCertificateAndDomain(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		domain string
		names  []string
		want   []string
		warn   bool
	}{
		"a wildcard for the domain, off the list": {domain: "previews.example-preview.net",
			names: []string{"*.previews.example-preview.net"},
			want:  []string{"serves *.previews.example-preview.net", "not on the Public Suffix List"}, warn: true},
		"a certificate for another name": {domain: "previews.example-preview.net",
			names: []string{"billet.example.com"}, want: []string{"does not name *.previews.example-preview.net"},
			warn: true},
		"a certificate for one preview host alone": {domain: "previews.example-preview.net",
			names: []string{"p1-00000000000000000000000000000000.previews.example-preview.net"},
			want:  []string{"does not name *.previews.example-preview.net"}, warn: true},
		"a domain on the list": {domain: "github.io", names: []string{"*.github.io"},
			want: []string{"github.io is on the Public Suffix List", "serves *.github.io"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{Server: &config.ServerConfig{Edge: &config.EdgeConfig{
				Previews: &config.EdgePreviewsConfig{Domain: tc.domain,
					TLS: &config.EdgeTLSConfig{CertFile: wildcardCert(t, tc.names...), KeyFile: "/unused"}},
			}}}

			var out bytes.Buffer
			reportEdgePreviews(cli.Env{Stdout: &out, Stderr: &out}, cfg)

			for _, w := range tc.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("%s: check said %q, want %q", name, out.String(), w)
				}
			}

			if got := strings.Contains(out.String(), "WARN"); got != tc.warn {
				t.Errorf("%s: check warned %t, want %t: %q", name, got, tc.warn, out.String())
			}
		})
	}
}

// A CERTIFICATE THAT CANNOT BE READ IS COULD-NOT-TELL, never a certificate that does not
// serve the previews.
func TestAnUnreadablePreviewsCertificateIsCouldNotTell(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Server: &config.ServerConfig{Edge: &config.EdgeConfig{
		Previews: &config.EdgePreviewsConfig{Domain: "previews.example-preview.net",
			TLS: &config.EdgeTLSConfig{CertFile: filepath.Join(t.TempDir(), "missing.crt"), KeyFile: "/unused"}},
	}}}

	var out bytes.Buffer
	reportEdgePreviews(cli.Env{Stdout: &out, Stderr: &out}, cfg)

	if !strings.Contains(out.String(), "could not tell whether the certificate") ||
		strings.Contains(out.String(), "does not name") {
		t.Errorf("an unreadable certificate was reported as %q", out.String())
	}
}
