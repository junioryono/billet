package efstunnel

import (
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"os"
	"testing"

	"github.com/junioryono/billet/internal/awssig"
)

// BILLET'S CERTIFICATE CARRIES EFS-UTILS' EXTENSIONS BYTE FOR BYTE, given the same key,
// instant and credential: a differential test against a certificate efs-utils' own code
// and openssl made (testdata/efsutils_driver.py writes one from an efs-utils checkout). It
// runs only where that certificate is named, by BILLET_EFSUTILS_CERT and
// BILLET_EFSUTILS_KEY, PEM files, made for the identity below. Passed against efs-utils
// 78cde8d and OpenSSL 3.0.13 on 2026-12-02.
func TestTheCertificateCarriesEFSUtilsExtensions(t *testing.T) {
	certPath, keyPath := os.Getenv("BILLET_EFSUTILS_CERT"), os.Getenv("BILLET_EFSUTILS_KEY")
	if certPath == "" || keyPath == "" {
		t.Skip("BILLET_EFSUTILS_CERT and BILLET_EFSUTILS_KEY name no certificate efs-utils made")
	}

	theirs := readCert(t, certPath)
	k := readKey(t, keyPath)

	// THE IDENTITY THE DRIVER WAS GIVEN, and the instant its certificate carries.
	id := Identity{FileSystem: "fs-0123456789abcdef0", AccessPoint: "fsap-0123456789abcdef0", Region: "us-west-2",
		Credentials: awssig.Credentials{AccessKeyID: "ASIAEXAMPLEEXAMPLE12",
			SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", SessionToken: "IQoJb3JpZ2luX2VjE+/token=="}}

	var auth clientAuth
	if _, err := asn1.Unmarshal(extension(t, theirs, "1.3.6.1.4.1.4843.7.2"), &auth); err != nil {
		t.Fatalf("efs-utils' client authentication does not read: %v", err)
	}

	der, err := Certificate(k, id, auth.Date)
	if err != nil {
		t.Fatalf("Certificate: %v", err)
	}

	ours, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	for _, oid := range []string{"1.3.6.1.4.1.4843.7.1", "1.3.6.1.4.1.4843.7.2", "1.3.6.1.4.1.4843.7.3"} {
		if a, b := extension(t, ours, oid), extension(t, theirs, oid); !bytes.Equal(a, b) {
			t.Errorf("extension %s differs:\nbillet    %x\nefs-utils %x", oid, a, b)
		}
	}

	if !bytes.Equal(ours.SubjectKeyId, theirs.SubjectKeyId) {
		t.Errorf("the key identifier is %x, efs-utils' %x", ours.SubjectKeyId, theirs.SubjectKeyId)
	}

	if !ours.NotBefore.Equal(theirs.NotBefore) || !ours.NotAfter.Equal(theirs.NotAfter) {
		t.Errorf("valid %s to %s, efs-utils' %s to %s", ours.NotBefore, ours.NotAfter, theirs.NotBefore,
			theirs.NotAfter)
	}
}

func readCert(t *testing.T, path string) *x509.Certificate {
	t.Helper()

	raw, err := os.ReadFile(path) //nolint:gosec // a test's named input
	if err != nil {
		t.Fatal(err)
	}

	block, _ := pem.Decode(raw)
	if block == nil {
		t.Fatalf("%s holds no PEM", path)
	}

	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	return cert
}

func readKey(t *testing.T, path string) *rsa.PrivateKey {
	t.Helper()

	raw, err := os.ReadFile(path) //nolint:gosec // a test's named input
	if err != nil {
		t.Fatal(err)
	}

	block, _ := pem.Decode(raw)
	if block == nil {
		t.Fatalf("%s holds no PEM", path)
	}

	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	k, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		t.Fatalf("%s is not an RSA key", path)
	}

	return k
}

func extension(t *testing.T, cert *x509.Certificate, oid string) []byte {
	t.Helper()

	for _, e := range cert.Extensions {
		if e.Id.String() == oid {
			return e.Value
		}
	}

	t.Fatalf("the certificate carries no extension %s", oid)

	return nil
}
