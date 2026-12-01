package config

import (
	"strings"
	"testing"
)

// previewEdge is goodEdge with the edge serving TLS itself and previews on a domain of
// their own.
func previewEdge(previews string) string {
	block := strings.Replace(goodEdge, "public_url: https://Billet.Example.com\n",
		"public_url: https://Billet.Example.com\ntls: {cert_file: /etc/billet/edge.crt, key_file: /etc/billet/edge.key}\n", 1)

	return block + previews
}

const goodPreviews = `previews:
  domain: previews.example-preview.net
  tls: {cert_file: /etc/billet/previews.crt, key_file: /etc/billet/previews.key}
`

func TestPreviewsOnADomainOfTheirOwnLoad(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, edgeYAML(previewEdge(goodPreviews))))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	e := cfg.Server.Edge

	if got := e.PreviewOrigin(3000, strings.Repeat("a", 32)); got != "https://p3000-"+strings.Repeat("a", 32)+
		".previews.example-preview.net" {
		t.Errorf("the preview origin is %q", got)
	}

	port, ws, ok := e.ParsePreviewHost("P3000-" + strings.Repeat("a", 32) + ".previews.example-preview.net")
	if !ok || port != 3000 || ws != strings.Repeat("a", 32) {
		t.Errorf("a preview host parsed as %d, %q, %t", port, ws, ok)
	}
}

// A HOST IS A PREVIEW'S ONLY AS THE EDGE NAMES ONE: one label under the domain, p, a port
// written plainly from 1 to 65535, a dash and a workspace.
func TestOnlyAPreviewsHostIsParsedAsOne(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, edgeYAML(previewEdge(goodPreviews))))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	for _, host := range []string{
		"billet.example.com",
		"previews.example-preview.net",
		"p3000-ws.other.example-preview.net.evil",
		"x.p3000-ws.previews.example-preview.net",
		"q3000-ws.previews.example-preview.net",
		"p03000-ws.previews.example-preview.net",
		"p0-ws.previews.example-preview.net",
		"p65536-ws.previews.example-preview.net",
		"p3000-.previews.example-preview.net",
		"p3000ws.previews.example-preview.net",
		"p3000-ws.previews.example-preview.netx",
	} {
		if port, ws, ok := cfg.Server.Edge.ParsePreviewHost(host); ok {
			t.Errorf("%q parsed as a preview's host: %d, %q", host, port, ws)
		}
	}
}

// EVERY PREVIEW RULE REFUSES ITS CASE, and says which.
func TestPreviewsRefuseWhatWouldShareASiteWithTheControlPlane(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		block, want string
	}{
		"no domain":            {"previews:\n  tls: {cert_file: /a, key_file: /b}\n", "domain is required"},
		"uppercase":            {"previews:\n  domain: Previews.Example-Preview.net\n  tls: {cert_file: /a, key_file: /b}\n", "lowercase"},
		"trailing dot":         {"previews:\n  domain: previews.example-preview.net.\n  tls: {cert_file: /a, key_file: /b}\n", "dot"},
		"an address":           {"previews:\n  domain: 10.0.0.1\n  tls: {cert_file: /a, key_file: /b}\n", "address"},
		"a single label":       {"previews:\n  domain: previews\n  tls: {cert_file: /a, key_file: /b}\n", "single label"},
		"a bad label":          {"previews:\n  domain: pre_views.example.net\n  tls: {cert_file: /a, key_file: /b}\n", "not a DNS name"},
		"the public host":      {"previews:\n  domain: billet.example.com\n  tls: {cert_file: /a, key_file: /b}\n", "around it"},
		"around the host":      {"previews:\n  domain: example.com\n  tls: {cert_file: /a, key_file: /b}\n", "around it"},
		"inside the host":      {"previews:\n  domain: previews.billet.example.com\n  tls: {cert_file: /a, key_file: /b}\n", "inside"},
		"the same site":        {"previews:\n  domain: previews.example.com\n  tls: {cert_file: /a, key_file: /b}\n", "registrable domain"},
		"localhost on https":   {"previews:\n  domain: previews.localhost\n  tls: {cert_file: /a, key_file: /b}\n", "under localhost"},
		"no certificate":       {"previews:\n  domain: previews.example-preview.net\n", "tls is required"},
		"a relative cert path": {"previews:\n  domain: previews.example-preview.net\n  tls: {cert_file: previews.crt, key_file: /b}\n", "absolute path"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Load(writeConfig(t, edgeYAML(previewEdge(tc.block))))
			if err == nil || !strings.Contains(err.Error(), "server.edge.previews") ||
				!strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: %v, want a refusal of server.edge.previews saying %q", name, err, tc.want)
			}
		})
	}
}

// A DOMAIN THAT IS ITSELF A PUBLIC SUFFIX MAY SHARE THE REGISTRABLE PART'S PARENT: no name
// under it shares a site with another.
func TestAPublicSuffixDomainIsItsOwnSite(t *testing.T) {
	t.Parallel()

	// github.io IS A SUFFIX, which the list cannot give a registrable domain: only the
	// exception keeps it apart, since a name the list cannot place is the same site.
	if sameSite("billet.example.com", "github.io") {
		t.Error("a domain on the Public Suffix List was taken for the same site as another")
	}

	if !sameSite("billet.example.com", "previews.example.com") {
		t.Error("two names under one registrable domain were taken for two sites")
	}

	if sameSite("billet.example.com", "previews.example-preview.net") {
		t.Error("two registrable domains were taken for one site")
	}

	// A NAME THE LIST CANNOT GIVE A REGISTRABLE DOMAIN IS NOT PROVED APART: co.uk has none.
	if !sameSite("co.uk", "previews.co.uk") {
		t.Error("a host the list cannot place was taken for another site")
	}
}

// AN INTERNATIONALISED PUBLIC HOST IS COMPARED IN ITS ASCII FORM: a preview domain under
// the same registrable domain written as punycode is the same site.
func TestAnInternationalisedPublicHostIsComparedAsABrowserDoes(t *testing.T) {
	t.Parallel()

	block := strings.Replace(previewEdge("previews:\n  domain: previews.xn--bcher-kva.example\n"+
		"  tls: {cert_file: /a, key_file: /b}\n"), "public_url: https://Billet.Example.com\n",
		"public_url: https://billet.bücher.example\n", 1)

	_, err := Load(writeConfig(t, edgeYAML(block)))
	if err == nil || !strings.Contains(err.Error(), "server.edge.previews") {
		t.Fatalf("a preview domain on the public host's site in another spelling loaded: %v", err)
	}
}

// AN HTTP EDGE ON LOOPBACK SERVES PREVIEWS UNDER LOCALHOST, AND NO TLS FOR THEM: a proxy in
// front terminates TLS for both, or a browser on this machine reaches both over http.
func TestALoopbackEdgeServesPreviewsUnderLocalhost(t *testing.T) {
	t.Parallel()

	loopback := strings.Replace(goodEdge, "public_url: https://Billet.Example.com\n",
		"public_url: http://127.0.0.1:8443\n", 1)

	if _, err := Load(writeConfig(t, edgeYAML(loopback+"previews:\n  domain: previews.localhost\n"))); err != nil {
		t.Fatalf("a loopback edge with previews under localhost: %v", err)
	}

	// AN IPv6 LOOPBACK EDGE TOO: an address is compared as itself, never as a name.
	v6 := strings.Replace(goodEdge, "public_url: https://Billet.Example.com\n", "public_url: http://[::1]:8443\n", 1)
	if _, err := Load(writeConfig(t, edgeYAML(v6+"previews:\n  domain: previews.localhost\n"))); err != nil {
		t.Fatalf("an IPv6 loopback edge with previews under localhost: %v", err)
	}

	for name, tc := range map[string]struct{ block, want string }{
		"a public domain": {"previews:\n  domain: previews.example-preview.net\n", "under localhost"},
		"a certificate":   {"previews:\n  domain: previews.localhost\n  tls: {cert_file: /a, key_file: /b}\n", "server.edge.tls is not"},
	} {
		_, err := Load(writeConfig(t, edgeYAML(loopback+tc.block)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want a refusal saying %q", name, err, tc.want)
		}
	}
}
