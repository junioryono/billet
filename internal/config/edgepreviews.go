package config

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// EdgePreviewsConfig is the domain a workspace's previews are served on (ADR-040): each
// preview port of each workspace is an origin of its own, p<port>-<workspace id>.<domain>,
// on the edge's listener. Absent, no preview is served.
type EdgePreviewsConfig struct {
	// Domain is the domain the preview origins are named under, lowercase and with no
	// trailing dot. It must not be the public origin's host, inside it, around it, or
	// share its registrable domain, unless it is a public suffix itself: a preview runs
	// a workspace's code, which must reach no cookie of the control plane's.
	Domain string `yaml:"domain"`
	// TLS is the wildcard certificate (*.<domain>) the edge serves to a preview, by
	// SNI. Required when the edge serves TLS itself; absent when a proxy on this host
	// terminates it for both.
	TLS *EdgeTLSConfig `yaml:"tls,omitempty"`
}

// The longest preview host label, p65535- and a workspace's 32-character id, and the
// longest domain that leaves room for it within a DNS name's 253.
const (
	previewLabelMax  = len("p65535-") + 32
	previewDomainMax = 253 - previewLabelMax - 1
)

// PreviewHost is the host a workspace's preview port is served at.
func (p *EdgePreviewsConfig) PreviewHost(port uint16, workspace string) string {
	return "p" + strconv.Itoa(int(port)) + "-" + workspace + "." + p.Domain
}

// PreviewOrigin is a preview's origin as a browser writes it, on the public origin's
// scheme and port. Valid only after Validate.
func (e *EdgeConfig) PreviewOrigin(port uint16, workspace string) string {
	u, err := url.Parse(e.PublicURL)
	if err != nil || e.Previews == nil {
		return ""
	}

	host := e.Previews.PreviewHost(port, workspace)
	if p := u.Port(); p != "" {
		host = net.JoinHostPort(host, p)
	}

	return u.Scheme + "://" + host
}

// previewErrors checks server.edge.previews against the edge it is served beside.
func (e *EdgeConfig) previewErrors() []error {
	p := e.Previews
	if p == nil {
		return nil
	}

	const field = "server.edge.previews"

	if err := previewDomainError(p.Domain); err != nil {
		return []error{err}
	}

	u, err := url.Parse(e.PublicURL)
	if err != nil || u.Hostname() == "" {
		// public_url's own refusal says why; the domain cannot be judged against it.
		return nil
	}

	var errs []error

	// THE HOST AS A BROWSER COMPARES IT: an internationalised name in its ASCII form, so
	// a preview domain written in one form is never taken for another site than a public
	// host written in the other.
	// An address is compared as itself, and only a name in its ASCII form.
	host := strings.ToLower(u.Hostname())

	ip := net.ParseIP(host)
	if ip == nil {
		ascii, err := idna.Lookup.ToASCII(host)
		if err != nil {
			return []error{fmt.Errorf("%s: the public origin's host is not a name a browser can compare sites by, so "+
				"no preview domain can be proved apart from it", field)}
		}

		host = ascii
	}
	loopbackOrigin := u.Scheme == "http"

	switch {
	case host == p.Domain || strings.HasSuffix(host, "."+p.Domain):
		errs = append(errs, fmt.Errorf("%s.domain %q is the public origin's host or around it: a preview, "+
			"which runs a workspace's code, could set cookies the control plane's origin receives. Use a "+
			"domain of its own", field, p.Domain))
	case strings.HasSuffix(p.Domain, "."+host):
		errs = append(errs, fmt.Errorf("%s.domain %q is inside the public origin's host: a preview could set "+
			"cookies for it. Use a domain of its own", field, p.Domain))
	case ip == nil && !loopbackOrigin && sameSite(host, p.Domain):
		errs = append(errs, fmt.Errorf("%s.domain %q shares a registrable domain with the public origin's host, "+
			"so a browser treats the two as one site: a preview could send the control plane requests with its "+
			"cookies. Use another registrable domain, or a domain that is itself on the Public Suffix List",
			field, p.Domain))
	}

	localhost := p.Domain == "localhost" || strings.HasSuffix(p.Domain, ".localhost")

	switch {
	case loopbackOrigin && !localhost:
		errs = append(errs, fmt.Errorf("%s.domain %q: on an http public origin a preview is http too, which a "+
			"browser allows only on localhost; use a domain under localhost, such as previews.localhost", field,
			p.Domain))
	case !loopbackOrigin && localhost:
		errs = append(errs, fmt.Errorf("%s.domain %q is under localhost, which only a browser on this machine "+
			"reaches; an https edge serves previews on a domain of its own", field, p.Domain))
	}

	switch {
	case e.TLS != nil && p.TLS == nil:
		errs = append(errs, fmt.Errorf("%s.tls is required: the edge serves TLS itself, so a preview's "+
			"wildcard certificate (*.%s) is named here and served by SNI", field, p.Domain))
	case e.TLS == nil && p.TLS != nil:
		errs = append(errs, fmt.Errorf("%s.tls is set but server.edge.tls is not: the edge's listener serves "+
			"no TLS, so a proxy in front terminates it for previews too", field))
	}

	if t := p.TLS; t != nil {
		for name, path := range map[string]string{"cert_file": t.CertFile, "key_file": t.KeyFile} {
			if path == "" || !filepath.IsAbs(path) {
				errs = append(errs, fmt.Errorf("%s.tls.%s must be an absolute path", field, name))
			}
		}
	}

	return errs
}

// previewDomainError refuses a domain a preview host cannot be named under.
func previewDomainError(domain string) error {
	const field = "server.edge.previews.domain"

	switch {
	case domain == "":
		return fmt.Errorf("%s is required: previews are served at p<port>-<workspace>.<domain>", field)
	case domain != strings.ToLower(domain):
		return fmt.Errorf("%s %q must be written in lowercase, as a browser writes a host", field, domain)
	case strings.HasSuffix(domain, "."):
		return fmt.Errorf("%s %q ends in a dot; write the name without it", field, domain)
	case len(domain) > previewDomainMax:
		return fmt.Errorf("%s is %d characters; a preview's host adds up to %d, and a name is at most 253, so "+
			"the domain is at most %d", field, len(domain), previewLabelMax+1, previewDomainMax)
	case net.ParseIP(domain) != nil:
		return fmt.Errorf("%s %q is an address; previews need a name each, under a domain", field, domain)
	case !strings.Contains(domain, ".") && domain != "localhost":
		return fmt.Errorf("%s %q is a single label, which no browser separates sites by; use a domain such as "+
			"previews-acme.net", field, domain)
	}

	for label := range strings.SplitSeq(domain, ".") {
		if !dnsLabel(label) {
			return fmt.Errorf("%s %q is not a DNS name: each label is 1 to 63 of a-z, 0-9 and -, not starting or "+
				"ending with -", field, domain)
		}
	}

	return nil
}

// dnsLabel says label is one label of a host name.
func dnsLabel(label string) bool {
	if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}

	for _, c := range label {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}

	return true
}

// sameSite says a browser treats a and b as one site: the same registrable domain,
// unless b is itself a public suffix, whose names no other name can share a site with. A
// name the list cannot place is taken for the same site: what cannot be proved apart is
// refused, never granted separation.
func sameSite(a, b string) bool {
	if suffix, _ := publicsuffix.PublicSuffix(b); suffix == b {
		return false
	}

	ra, errA := publicsuffix.EffectiveTLDPlusOne(a)
	rb, errB := publicsuffix.EffectiveTLDPlusOne(b)

	if errA != nil || errB != nil {
		return true
	}

	return ra == rb
}

// ParsePreviewHost is the port and workspace a preview host names, under the configured
// domain, or false for a host that is not a preview's. A port written with a leading zero,
// or above 65535, is no preview's.
func (e *EdgeConfig) ParsePreviewHost(host string) (uint16, string, bool) {
	if e == nil || e.Previews == nil {
		return 0, "", false
	}

	label, ok := strings.CutSuffix(strings.ToLower(host), "."+e.Previews.Domain)
	if !ok || strings.Contains(label, ".") {
		return 0, "", false
	}

	rest, ok := strings.CutPrefix(label, "p")
	if !ok {
		return 0, "", false
	}

	portText, workspace, ok := strings.Cut(rest, "-")
	if !ok || workspace == "" {
		return 0, "", false
	}

	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 || strconv.FormatUint(port, 10) != portText {
		return 0, "", false
	}

	return uint16(port), workspace, true
}
