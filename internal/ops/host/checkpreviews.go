package host

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"

	"golang.org/x/net/publicsuffix"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
)

// reportEdgePreviews says what a workspace's previews are served with (ADR-040): whether
// the wildcard certificate covers every preview host, and whether the preview domain is on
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

	switch err := certificateCovers(p.TLS.CertFile, "p1-"+previewProbeWorkspace+"."+p.Domain); {
	case err != nil:
		fmt.Fprintf(env.Stdout, "previews WARN the certificate in %s does not serve the preview hosts "+
			"(*.%s): %v\n", p.TLS.CertFile, p.Domain, err)
	default:
		fmt.Fprintf(env.Stdout, "previews the certificate in %s serves *.%s\n", p.TLS.CertFile, p.Domain)
	}
}

// previewProbeWorkspace is a workspace id no workspace has, for asking whether a
// certificate covers a preview host.
const previewProbeWorkspace = "00000000000000000000000000000000"

// certificateCovers says the first certificate in file names host, or why not.
func certificateCovers(file, host string) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return fmt.Errorf("%s holds no PEM certificate", file)
	}

	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return err
	}

	return cert.VerifyHostname(host)
}
