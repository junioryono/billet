package efstunnel

import (
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/hex"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/awssig"
)

var (
	testKeyOnce sync.Once
	testKey     *rsa.PrivateKey
)

// key is one RSA key the package's tests share: a 3072-bit key takes a second to make.
func key(t *testing.T) *rsa.PrivateKey {
	t.Helper()

	testKeyOnce.Do(func() {
		k, err := NewKey()
		if err != nil {
			panic(err)
		}

		testKey = k
	})

	return testKey
}

func identity() Identity {
	return Identity{FileSystem: "fs-0123456789abcdef0", AccessPoint: "fsap-0123456789abcdef0", Region: "us-west-2",
		Credentials: awssig.Credentials{AccessKeyID: "ASIAEXAMPLEEXAMPLE12",
			SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", SessionToken: "IQoJb3JpZ2luX2VjE+/token=="}}
}

// THE CANONICAL REQUEST IS EFS'S, BYTE FOR BYTE: its query sorted and each value escaped
// once as a form value (a slash, a plus and an equals sign in the token escaped), the
// host its file system's id with no blank line after it, and the empty payload's digest.
func TestTheCanonicalRequestIsEFSs(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 2, 9, 30, 5, 0, time.UTC)

	want := "GET\n/\n" +
		"Action=Connect&PublicKeyHash=abc123" +
		"&X-Amz-Algorithm=AWS4-HMAC-SHA256" +
		"&X-Amz-Credential=ASIAEXAMPLEEXAMPLE12%2F20261202%2Fus-west-2%2Felasticfilesystem%2Faws4_request" +
		"&X-Amz-Date=20261202T093005Z&X-Amz-Expires=86400" +
		"&X-Amz-Security-Token=IQoJb3JpZ2luX2VjE%2B%2Ftoken%3D%3D&X-Amz-SignedHeaders=host\n" +
		"host:fs-0123456789abcdef0\nhost\n" +
		"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	if got := CanonicalRequest(identity(), "abc123", now); got != want {
		t.Errorf("the canonical request is\n%s\nwant\n%s", got, want)
	}

	noToken := identity()
	noToken.Credentials.SessionToken = ""

	if got := CanonicalRequest(noToken, "abc123", now); strings.Contains(got, "Security-Token") {
		t.Errorf("a credential with no session token signs one: %s", got)
	}
}

// THE SIGNATURE IS SIGV4'S OVER THAT REQUEST, recomputed here from the chain's definition
// rather than through the signer.
func TestTheSignatureIsSigV4sOverTheConnectRequest(t *testing.T) {
	t.Parallel()

	id, now := identity(), time.Date(2026, 12, 2, 9, 30, 5, 0, time.UTC)

	got, err := Signature(id, "abc123", now)
	if err != nil {
		t.Fatalf("Signature: %v", err)
	}

	mac := func(k []byte, s string) []byte {
		h := hmac.New(sha256.New, k)
		h.Write([]byte(s))

		return h.Sum(nil)
	}

	sum := sha256.Sum256([]byte(CanonicalRequest(id, "abc123", now)))
	toSign := "AWS4-HMAC-SHA256\n20261202T093005Z\n20261202/us-west-2/elasticfilesystem/aws4_request\n" +
		hex.EncodeToString(sum[:])
	k := mac(mac(mac(mac([]byte("AWS4"+id.Credentials.SecretAccessKey), "20261202"), "us-west-2"),
		"elasticfilesystem"), "aws4_request")

	if want := hex.EncodeToString(mac(k, toSign)); got != want {
		t.Errorf("Signature = %s, want %s", got, want)
	}
}

// THE CERTIFICATE CARRIES WHAT EFS READS: the access point and the file system as UTF-8
// strings, and the client's authentication (its key id, its signature's ASCII hex over
// this very key, the instant, the session token tagged [0]), self-signed, valid from 15
// minutes before it was made to 3 hours after, its key identifier the key's SHA-1.
func TestTheCertificateCarriesWhatEFSReads(t *testing.T) {
	t.Parallel()

	k, id := key(t), identity()
	now := time.Date(2026, 12, 2, 9, 30, 5, 700, time.UTC)

	der, err := Certificate(k, id, now)
	if err != nil {
		t.Fatalf("Certificate: %v", err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("the certificate does not parse: %v", err)
	}

	// SIGNED BY ITS OWN KEY; it declares no basic constraints, as efs-utils' does not, so
	// it is checked as a signature rather than as an issuer's.
	if err := cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature); err != nil {
		t.Errorf("the certificate is not self-signed: %v", err)
	}

	at := now.Truncate(time.Second)
	if !cert.NotBefore.Equal(at.Add(-15*time.Minute)) || !cert.NotAfter.Equal(at.Add(3*time.Hour)) {
		t.Errorf("valid %s to %s, want 15 minutes before %s to 3 hours after", cert.NotBefore, cert.NotAfter, at)
	}

	keyHash, err := PublicKeyHash(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	spki := struct {
		Algorithm asn1.RawValue
		Key       asn1.BitString
	}{}
	if _, err := asn1.Unmarshal(cert.RawSubjectPublicKeyInfo, &spki); err != nil {
		t.Fatal(err)
	}

	if sum := sha1.Sum(spki.Key.Bytes); hex.EncodeToString(sum[:]) != keyHash ||
		hex.EncodeToString(cert.SubjectKeyId) != keyHash {
		t.Errorf("the key hash is %s and the key identifier %x, want both the certificate key's SHA-1", keyHash,
			cert.SubjectKeyId)
	}

	exts := map[string][]byte{}
	for _, e := range cert.Extensions {
		exts[e.Id.String()] = e.Value
	}

	for oid, want := range map[string]string{"1.3.6.1.4.1.4843.7.1": id.AccessPoint,
		"1.3.6.1.4.1.4843.7.3": id.FileSystem} {
		var got string
		if rest, err := asn1.UnmarshalWithParams(exts[oid], &got, "utf8"); err != nil || len(rest) > 0 ||
			got != want || exts[oid][0] != asn1.TagUTF8String {
			t.Errorf("extension %s = %q (%v), want UTF8String %q", oid, got, err, want)
		}
	}

	var auth clientAuth
	if rest, err := asn1.Unmarshal(exts["1.3.6.1.4.1.4843.7.2"], &auth); err != nil || len(rest) > 0 {
		t.Fatalf("the client's authentication does not read back: %v", err)
	}

	signature, err := Signature(id, keyHash, at)
	if err != nil {
		t.Fatal(err)
	}

	if auth.AccessKeyID != id.Credentials.AccessKeyID || string(auth.Signature) != signature ||
		!auth.Date.Equal(at) || auth.SessionToken != id.Credentials.SessionToken {
		t.Errorf("the client's authentication is %+v, want the key id, the signature %s over this key, %s and the "+
			"token", auth, signature, at)
	}
}

// AN IDENTITY EFS WOULD NOT AUTHORISE IS REFUSED BEFORE ANYTHING IS SIGNED, and no refusal
// quotes the credential.
func TestAMalformedIdentityIsRefusedQuotingNoCredential(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(*Identity){
		"no file system":        func(id *Identity) { id.FileSystem = "" },
		"an access point's arn": func(id *Identity) { id.AccessPoint = "arn:aws:x" },
		"no region":             func(id *Identity) { id.Region = "" },
		"a short key id":        func(id *Identity) { id.Credentials.AccessKeyID = "ASIA" },
		"no secret":             func(id *Identity) { id.Credentials.SecretAccessKey = "" },
		"a token with a space":  func(id *Identity) { id.Credentials.SessionToken = "a b" },
	} {
		id := identity()
		edit(&id)

		_, err := Certificate(key(t), id, time.Now())
		if err == nil {
			t.Errorf("%s: a certificate was made", name)

			continue
		}

		if s := err.Error(); strings.Contains(s, "wJalrXUtnFEMI") || strings.Contains(s, "IQoJb3JpZ2lu") {
			t.Errorf("%s: the refusal quotes the credential: %s", name, s)
		}
	}
}

// THE NAME A MOUNT TARGET IS VERIFIED BY is its file system's in its region.
func TestTheServerNameIsTheFileSystemsInItsRegion(t *testing.T) {
	t.Parallel()

	if got := identity().ServerName(); got != "fs-0123456789abcdef0.efs.us-west-2.amazonaws.com" {
		t.Errorf("ServerName = %s", got)
	}
}
