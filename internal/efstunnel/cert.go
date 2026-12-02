// Package efstunnel is a node's IAM/TLS tunnel to an EFS mount target (#1178): the client
// certificate EFS authorises an IAM mount by, and the TLS connection that carries a guest's
// NFS to one owner's access point. Its protocol follows efs-utils (MIT), read from source at
// commit 78cde8d (2026-11-29) and cited in docs/reference/upstream-references.md; nothing of
// it is copied.
package efstunnel

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // EFS's PublicKeyHash is SHA-1 of the key, as RFC 5280's key identifier is
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/awssig"
)

// Service is the SigV4 service an IAM mount is signed for.
const Service = "elasticfilesystem"

var (
	// The extensions EFS reads from a client certificate.
	oidAccessPoint = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 4843, 7, 1}
	oidClientAuth  = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 4843, 7, 2}
	oidFileSystem  = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 4843, 7, 3}

	accessKeyIDRe  = regexp.MustCompile(`^[A-Za-z0-9_]{16,128}$`)
	sessionTokenRe = regexp.MustCompile(`^[A-Za-z0-9+/=_-]+$`)
	fileSystemRe   = regexp.MustCompile(`^fs-[0-9a-f]{8,40}$`)
	accessPointRe  = regexp.MustCompile(`^fsap-[0-9a-f]{8,40}$`)
	regionRe       = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d+$`)
)

const (
	// A certificate is valid from 15 minutes before it is made to 3 hours after, as
	// efs-utils makes its own; billet makes one for every connection.
	notBeforeSkew = 15 * time.Minute
	notAfterLife  = 3 * time.Hour
	// KeyBits is an RSA key's size, as efs-utils generates.
	KeyBits = 3072
)

// Identity is what one connection is authorised as: one owner's access point on one file
// system, in its region, under the credential the control plane minted for it.
type Identity struct {
	FileSystem  string
	AccessPoint string
	Region      string
	Credentials awssig.Credentials
}

// Check refuses an identity EFS would not authorise or a certificate could not carry.
func (id Identity) Check() error {
	switch {
	case !fileSystemRe.MatchString(id.FileSystem):
		return fmt.Errorf("efstunnel: %q is not a file system id", id.FileSystem)
	case !accessPointRe.MatchString(id.AccessPoint):
		return fmt.Errorf("efstunnel: %q is not an access point id", id.AccessPoint)
	case !regionRe.MatchString(id.Region):
		return fmt.Errorf("efstunnel: %q is not a region", id.Region)
	case !accessKeyIDRe.MatchString(id.Credentials.AccessKeyID):
		return errors.New("efstunnel: the credential's access key id is malformed")
	case id.Credentials.SecretAccessKey == "":
		return errors.New("efstunnel: the credential has no secret")
	case id.Credentials.SessionToken != "" && !sessionTokenRe.MatchString(id.Credentials.SessionToken):
		return errors.New("efstunnel: the credential's session token is malformed")
	}

	return nil
}

// ServerName is the name a mount target's certificate is verified against.
func (id Identity) ServerName() string {
	// CHINA'S REGIONS ANSWER UNDER THEIR PARTITION'S OWN SUFFIX, as efs-utils' configuration
	// names it for each.
	suffix := ".amazonaws.com"
	if strings.HasPrefix(id.Region, "cn-") {
		suffix = ".amazonaws.com.cn"
	}

	return id.FileSystem + ".efs." + id.Region + suffix
}

// clientAuth is the efs_client_auth SEQUENCE. Its signature is the hex signature's ASCII
// text, as efs-utils' OCTETSTRING config entry encodes it.
type clientAuth struct {
	AccessKeyID  string    `asn1:"utf8"`
	Signature    []byte    //nolint:tagliatelle // DER, no tag
	Date         time.Time `asn1:"utc"`
	SessionToken string    `asn1:"utf8,explicit,tag:0,optional"`
}

// Certificate is a self-signed client certificate for one connection made at now, under
// key, authorising it as id; it is never written anywhere.
func Certificate(key *rsa.PrivateKey, id Identity, now time.Time) ([]byte, error) {
	return certificate(key, id, now, true)
}

// certificate is Certificate, naming id's access point only when withAccessPoint: a
// certificate naming none is never one a tunnel makes, and exists for the live test that
// shows the file system's policy refuses it.
func certificate(key *rsa.PrivateKey, id Identity, now time.Time, withAccessPoint bool) ([]byte, error) {
	if key == nil {
		return nil, errors.New("efstunnel: no key")
	}

	if err := id.Check(); err != nil {
		return nil, err
	}

	// SECOND PRECISION, AS THE CERTIFICATE'S UTCTIME AND THE SIGNATURE'S DATE ARE ONE
	// INSTANT.
	now = now.UTC().Truncate(time.Second)

	keyHash, err := PublicKeyHash(&key.PublicKey)
	if err != nil {
		return nil, err
	}

	signature, err := Signature(id, keyHash, now)
	if err != nil {
		return nil, err
	}

	auth, err := asn1.Marshal(clientAuth{AccessKeyID: id.Credentials.AccessKeyID, Signature: []byte(signature),
		Date: now, SessionToken: id.Credentials.SessionToken})
	if err != nil {
		return nil, fmt.Errorf("efstunnel: encode the client's authentication: %w", err)
	}

	ap, err := asn1.MarshalWithParams(id.AccessPoint, "utf8")
	if err != nil {
		return nil, err
	}

	fs, err := asn1.MarshalWithParams(id.FileSystem, "utf8")
	if err != nil {
		return nil, err
	}

	keyID, err := hex.DecodeString(keyHash)
	if err != nil {
		return nil, err
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, fmt.Errorf("efstunnel: a serial number: %w", err)
	}

	template := &x509.Certificate{
		SerialNumber:       serial,
		Subject:            pkix.Name{CommonName: "billet"},
		NotBefore:          now.Add(-notBeforeSkew),
		NotAfter:           now.Add(notAfterLife),
		SignatureAlgorithm: x509.SHA256WithRSA,
		SubjectKeyId:       keyID,
		ExtraExtensions: []pkix.Extension{
			{Id: oidAccessPoint, Value: ap},
			{Id: oidClientAuth, Value: auth},
			{Id: oidFileSystem, Value: fs},
		},
	}

	if !withAccessPoint {
		template.ExtraExtensions = template.ExtraExtensions[1:]
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, crypto.Signer(key))
	if err != nil {
		return nil, fmt.Errorf("efstunnel: sign the client certificate: %w", err)
	}

	return der, nil
}

// PublicKeyHash is the SHA-1 hex of pub's subjectPublicKey, its BIT STRING's content after
// the unused-bits octet: RFC 5280's key identifier, which the signature binds to the key.
func PublicKeyHash(pub *rsa.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("efstunnel: encode the public key: %w", err)
	}

	var spki struct {
		Algorithm pkix.AlgorithmIdentifier
		Key       asn1.BitString
	}

	if rest, err := asn1.Unmarshal(der, &spki); err != nil || len(rest) > 0 {
		return "", errors.New("efstunnel: the public key does not read back")
	}

	sum := sha1.Sum(spki.Key.Bytes) //nolint:gosec // the protocol's hash

	return hex.EncodeToString(sum[:]), nil
}

// CanonicalRequest is the "Connect" request an IAM mount's signature is over, at now: not
// an HTTP request's canonical form, since its only header, host, is the file system's id
// and no blank line follows it, and its payload is the empty string's digest.
func CanonicalRequest(id Identity, keyHash string, now time.Time) string {
	now = now.UTC()

	q := url.Values{}
	q.Set("Action", "Connect")
	q.Set("PublicKeyHash", keyHash)
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", id.Credentials.AccessKeyID+"/"+awssig.Scope(id.Region, Service, now))
	q.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	q.Set("X-Amz-Expires", "86400")
	q.Set("X-Amz-SignedHeaders", "host")

	if id.Credentials.SessionToken != "" {
		q.Set("X-Amz-Security-Token", id.Credentials.SessionToken)
	}

	// SORTED BY KEY, EACH VALUE ESCAPED AS A FORM VALUE ONCE, as efs-utils' quote_plus
	// does.
	return strings.Join([]string{"GET", "/", q.Encode(), "host:" + id.FileSystem, "host", awssig.SHA256Hex(nil)},
		"\n")
}

// Signature is the hex SigV4 signature of the Connect request at now.
func Signature(id Identity, keyHash string, now time.Time) (string, error) {
	return awssig.SignCanonical(id.Credentials, id.Region, Service, now, CanonicalRequest(id, keyHash, now))
}

// NewKey is a fresh RSA key of KeyBits, held in memory for one tunnel.
func NewKey() (*rsa.PrivateKey, error) {
	key, err := rsa.GenerateKey(rand.Reader, KeyBits)
	if err != nil {
		return nil, fmt.Errorf("efstunnel: generate a key: %w", err)
	}

	return key, nil
}
