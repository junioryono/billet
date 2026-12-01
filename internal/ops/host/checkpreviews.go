package host

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"slices"

	"golang.org/x/net/publicsuffix"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/regularfile"
)

// reportEdgePreviews says what a workspace's previews are served with (ADR-040): whether
// the wildcard certificate names every preview host, and whether the preview domain is on
// the Public Suffix List. ADVISORY: a domain off the list still serves, but a browser
// treats every preview under it as one site, so one workspace's code can set a cookie the
// next workspace's preview receives.
func reportEdgePreviews(env cli.Env, cfg *config.Config) {
	if cfg.Server == nil || cfg.Server.Edge == nil || cfg.Server.Edge.Previews == nil {
		return
	}

	p := cfg.Server.Edge.Previews

	if suffix, _ := publicsuffix.PublicSuffix(p.Domain); suffix == p.Domain {
		fmt.Fprintf(env.Stdout, "previews %s is on the Public Suffix List: each preview is a site of its own\n",
			p.Domain)
	} else {
		fmt.Fprintf(env.Stdout, "previews WARN %s is not on the Public Suffix List this billet carries: a browser "+
			"treats every preview under it as one site, so a workspace's code can set a cookie another "+
			"workspace's preview receives. Submit the domain to the list (publicsuffix.org), or accept that "+
			"risk between workspaces\n", p.Domain)
	}

	if p.TLS == nil {
		return
	}

	wildcard := "*." + p.Domain

	names, err := certificateNames(p.TLS.CertFile)

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "previews could not tell whether the certificate in %s serves %s: %v\n",
			p.TLS.CertFile, wildcard, err)
	case !slices.Contains(names, wildcard):
		fmt.Fprintf(env.Stdout, "previews WARN the certificate in %s does not name %s, which every preview host "+
			"needs\n", p.TLS.CertFile, wildcard)
	default:
		fmt.Fprintf(env.Stdout, "previews the certificate in %s serves %s\n", p.TLS.CertFile, wildcard)
	}
}

// maxCertificateBytes bounds what is read of a certificate file.
const maxCertificateBytes = 1 << 20

// certificateNames is the DNS names the first certificate in file holds, read as a
// regular file and bounded, or why they could not be read.
func certificateNames(file string) ([]string, error) {
	f, _, err := regularfile.Open(file, regularfile.Options{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxCertificateBytes))
	if err != nil {
		return nil, err
	}

	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("it holds no PEM certificate")
	}

	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}

	return cert.DNSNames, nil
}
