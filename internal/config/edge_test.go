package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// edgeYAML is validConfig, which serves the organisation acme, with a
// `server.edge` block.
func edgeYAML(block string) string {
	indented := "  edge:\n"
	for _, line := range strings.Split(strings.TrimRight(block, "\n"), "\n") {
		indented += "    " + line + "\n"
	}

	return strings.Replace(validConfig, "  max_memory: 480GiB\n", "  max_memory: 480GiB\n"+indented, 1)
}

const goodEdge = `listen: 127.0.0.1:8443
public_url: https://Billet.Example.com
session_lifetime: 8h
authorization_recheck: 2m
github:
  client_id: Iv23liExample
  client_secret_file: /etc/billet/signin-client-secret
oidc:
  - name: corp
    issuer: https://idp.example.com/realms/ci
    audience: billet
    client_id: billet-web
    client_secret_env: BILLET_OIDC_SECRET
    required_claim:
      name: groups
      value: ci-readers
    grant:
      owners: [acme]
      repositories: [acme/infra]
`

// fromMarker is s from the first marker on, the marker included; a marker s does
// not hold is a test written wrong.
func fromMarker(s, marker string) string {
	_, after, ok := strings.Cut(s, marker)
	if !ok {
		panic("edge_test: " + marker + " is not in the config")
	}

	return marker + after
}

func TestAGoodEdgeLoads(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, edgeYAML(goodEdge)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	e := cfg.Server.Edge
	if e == nil {
		t.Fatal("server.edge was not read")
	}
	if got := e.Origin(); got != "https://billet.example.com" {
		t.Errorf("origin = %q; want the host lower-cased, with no path", got)
	}
	if !e.Secure() || e.Lifetime() != 8*time.Hour || e.Recheck() != 2*time.Minute {
		t.Errorf("secure %v, lifetime %s, recheck %s", e.Secure(), e.Lifetime(), e.Recheck())
	}
	if len(e.OIDC) != 1 || e.OIDC[0].RequiredClaim == nil || e.OIDC[0].Grant.Repositories[0] != "acme/infra" {
		t.Errorf("oidc = %+v", e.OIDC)
	}

	owners, repos := cfg.ServedScope()
	if !slices.Equal(owners, []string{"acme"}) || len(repos) != 0 {
		t.Errorf("served scope = %v, %v; want acme whole", owners, repos)
	}
}

// THE DEFAULTS, for a block that writes neither duration.
func TestAnEdgeWithoutDurationsTakesTheDefaults(t *testing.T) {
	t.Parallel()

	block := strings.Replace(goodEdge, "session_lifetime: 8h\nauthorization_recheck: 2m\n", "", 1)
	cfg, err := Load(writeConfig(t, edgeYAML(block)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if e := cfg.Server.Edge; e.Lifetime() != DefaultSessionLifetime || e.Recheck() != DefaultAuthorizationRecheck {
		t.Errorf("lifetime %s, recheck %s; want the defaults", e.Lifetime(), e.Recheck())
	}
}

// EACH RULE IN BOTH DIRECTIONS: the edit that breaks it is refused with the
// rule's own words, and the edit beside it that keeps it loads.
func TestTheEdgeRefusesWhatItCannotServeSafely(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, from, to string
		// want is a clause of the refusal, or empty for an edit that loads.
		want string
	}{
		{"a remote listen", "listen: 127.0.0.1:8443", "listen: 0.0.0.0:8443", "not a loopback address"},
		{"a name for loopback", "listen: 127.0.0.1:8443", "listen: localhost:8443", "not a loopback address"},
		{"a remote listen without TLS", "listen: 127.0.0.1:8443", "listen: 0.0.0.0:8443\nallow_remote: true",
			"server.edge.tls is not set"},
		{"a remote listen with TLS", "listen: 127.0.0.1:8443",
			"listen: 0.0.0.0:8443\nallow_remote: true\ntls:\n  cert_file: /etc/billet/edge.crt\n  key_file: /etc/billet/edge.key",
			""},
		{"a relative certificate", "listen: 127.0.0.1:8443",
			"listen: 127.0.0.1:8443\ntls:\n  cert_file: edge.crt\n  key_file: /etc/billet/edge.key",
			"tls.cert_file must be an absolute path"},
		{"the wire's socket", "listen: 127.0.0.1:8443", "listen: 127.0.0.1:7717", "which are the same socket"},
		{"no public url", "public_url: https://Billet.Example.com\n", "", "public_url is required"},
		{"http off this machine", "public_url: https://Billet.Example.com", "public_url: http://billet.example.com",
			"is http on a host that is not this machine"},
		{"http on loopback", "public_url: https://Billet.Example.com", "public_url: http://127.0.0.1:8443", ""},
		{"http on localhost", "public_url: https://Billet.Example.com", "public_url: http://localhost:8443", ""},
		{"a path", "public_url: https://Billet.Example.com", "public_url: https://billet.example.com/billet",
			"must be an origin alone"},
		{"a query", "public_url: https://Billet.Example.com", "public_url: https://billet.example.com/?x=1",
			"must be an origin alone"},
		{"another scheme", "public_url: https://Billet.Example.com", "public_url: ftp://billet.example.com",
			"must be https"},
		{"a relative url", "public_url: https://Billet.Example.com", "public_url: billet.example.com",
			"is not an absolute URL"},
		{"no host", "public_url: https://Billet.Example.com", "public_url: https://:8443", "is not an absolute URL"},
		{"a fragment", "public_url: https://Billet.Example.com", "public_url: https://billet.example.com/#x",
			"must be an origin alone"},
		{"an empty fragment", "public_url: https://Billet.Example.com", "public_url: https://billet.example.com#",
			"must be an origin alone"},
		{"an escaped path", "public_url: https://Billet.Example.com", "public_url: https://billet.example.com/%2F",
			"must be an origin alone"},
		{"a user", "public_url: https://Billet.Example.com", "public_url: https://alice@billet.example.com",
			"must be an origin alone"},
		{"the default port", "public_url: https://Billet.Example.com", "public_url: https://billet.example.com:443",
			"names its scheme's default port"},
		{"an empty port", "public_url: https://Billet.Example.com", `public_url: "https://billet.example.com:"`,
			"ends its host in a colon with no port"},
		{"a host outside ASCII", "public_url: https://Billet.Example.com", "public_url: https://bücher.example",
			"names a host outside ASCII"},
		{"a host with a character no name has", "public_url: https://Billet.Example.com",
			"public_url: https://a;b.example", "a character other than a letter"},
		{"a shortened address", "public_url: https://Billet.Example.com", "public_url: https://127.1",
			"names a host ending in a number"},
		{"http's default port", "public_url: https://Billet.Example.com", "public_url: http://localhost:80",
			"names its scheme's default port"},
		{"port zero", "public_url: https://Billet.Example.com", "public_url: https://billet.example.com:0",
			"not a number from 1 to 65535"},
		{"a padded port", "public_url: https://Billet.Example.com", "public_url: https://billet.example.com:08443",
			"not a number from 1 to 65535"},
		{"another port", "public_url: https://Billet.Example.com", "public_url: https://billet.example.com:8443", ""},
		{"localhost in capitals", "public_url: https://Billet.Example.com", "public_url: http://LOCALHOST:8443", ""},
		{"an unspecified address", "public_url: https://Billet.Example.com", "public_url: https://0.0.0.0:8443",
			"names an unspecified address"},
		{"an address written long", "public_url: https://Billet.Example.com", "public_url: https://[0:0:0:0:0:0:0:1]:8443",
			"write ::1"},
		{"a trailing dot", "public_url: https://Billet.Example.com", "public_url: https://billet.example.com.",
			"ends its host in a dot"},
		{"a lifetime too short", "session_lifetime: 8h", "session_lifetime: 1m", "must be between"},
		{"a lifetime too long", "session_lifetime: 8h", "session_lifetime: 400h", "must be between"},
		{"a lifetime that is not a duration", "session_lifetime: 8h", "session_lifetime: a day",
			"is not a Go duration"},
		{"a recheck too short", "authorization_recheck: 2m", "authorization_recheck: 5s", "must be at least"},
		{"a recheck past the lifetime", "authorization_recheck: 2m", "authorization_recheck: 9h",
			"longer than the session's lifetime"},
		{"nobody to sign in", fromMarker(goodEdge, "github:"), "", "names neither github nor"},
		{"a client id with a slash", "client_id: Iv23liExample", "client_id: Iv23/liExample",
			"must be the sign-in App's client id"},
		{"no secret", "  client_secret_file: /etc/billet/signin-client-secret\n", "",
			"one of client_secret_env and client_secret_file is required"},
		{"two secrets", "  client_secret_file: /etc/billet/signin-client-secret\n",
			"  client_secret_file: /etc/billet/signin-client-secret\n  client_secret_env: SIGNIN\n", "both set"},
		{"a relative secret file", "client_secret_file: /etc/billet/signin-client-secret",
			"client_secret_file: signin-client-secret", "client_secret_file must be an absolute path"},
		{"the secret itself as the variable", "client_secret_env: BILLET_OIDC_SECRET",
			"client_secret_env: 0123abcd:secret", "not a legal environment variable name"},
		{"an issuer over http", "issuer: https://idp.example.com/realms/ci", "issuer: http://idp.example.com",
			"issuer must be an https URL"},
		{"an issuer with a query", "issuer: https://idp.example.com/realms/ci",
			"issuer: https://idp.example.com/?x", "issuer must be an https URL"},
		{"an issuer past 255 characters", "issuer: https://idp.example.com",
			"issuer: https://idp.example.com/" + strings.Repeat("r", 232), "is longer than 255 characters"},
		{"no audience", "    audience: billet\n", "", "audience is required"},
		{"an audience that is the client id", "    audience: billet\n", "    audience: billet-web\n", "must differ"},
		{"a secret without a client", "    client_id: billet-web\n", "", "without a client_id"},
		{"a client without a secret", "    client_secret_env: BILLET_OIDC_SECRET\n", "",
			"server.edge.oidc[0]: one of client_secret_env and client_secret_file is required"},
		{"an issuer with an empty fragment", "issuer: https://idp.example.com/realms/ci",
			"issuer: https://idp.example.com/realms/ci#", "issuer must be an https URL"},
		{"an issuer with a user", "issuer: https://idp.example.com/realms/ci",
			"issuer: https://me@idp.example.com", "issuer must be an https URL"},
		{"an issuer with no host", "issuer: https://idp.example.com/realms/ci", "issuer: https://:443",
			"issuer must be an https URL"},
		{"an issuer on port zero", "issuer: https://idp.example.com/realms/ci", "issuer: https://idp.example.com:0",
			"issuer must be an https URL"},
		{"an issuer on a port", "issuer: https://idp.example.com/realms/ci", "issuer: https://idp.example.com:8443", ""},
		{"a bearer-only issuer", "    client_id: billet-web\n    client_secret_env: BILLET_OIDC_SECRET\n", "", ""},
		{"a claim with no value", "      value: ci-readers\n", "", "needs both a name and a value"},
		{"an owner not served", "owners: [acme]", "owners: [globex]", "not an organisation this deployment serves"},
		{"a repository not served", "repositories: [acme/infra]", "repositories: [globex/infra]",
			"which this deployment does not serve"},
		{"a repository of a served owner, any case", "repositories: [acme/infra]", "repositories: [ACME/infra]", ""},
		{"a repository that is not owner/name", "repositories: [acme/infra]", "repositories: [infra]",
			"is not owner/name"},
		{"an empty grant", "      owners: [acme]\n      repositories: [acme/infra]\n", "      {}\n",
			"names no owner and no repository"},
		{"an issuer name that is not a name", "name: corp", "name: \"corp issuer\"", "name must be a letter"},
	} {
		if !strings.Contains(goodEdge, tc.from) {
			t.Fatalf("%s: the good block has changed, so this edit tests nothing", tc.name)
		}

		_, err := Load(writeConfig(t, edgeYAML(strings.Replace(goodEdge, tc.from, tc.to, 1))))
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v; want one saying %q", tc.name, err, tc.want)
		}
	}
}

// assertionEdge is an edge whose issuer signs people in from an identity-aware
// proxy's assertion, and lets them link their GitHub account.
const assertionEdge = `listen: 127.0.0.1:8443
public_url: https://billet.example.com
github:
  client_id: Iv23liExample
  client_secret_file: /etc/billet/signin-client-secret
oidc:
  - name: access
    issuer: https://acme.cloudflareaccess.com
    audience: 4714c1358e65fe4b408ad6d432a5f878f08194bdb4752441fd56faefa9b2b6f2
    assertion:
      header: Cf-Access-Jwt-Assertion
    link_github: true
    grant:
      owners: [acme]
  - name: plain
    issuer: https://plain.cloudflareaccess.com
    audience: 0d3e9cf2a07c6bb5d93e2a61d9cc3d8f3a3ee10a5f9b5ce26a6bc01e8e2a04ad
    assertion:
      header: Cf-Access-Jwt-Assertion
      cookie: CF_Authorization
    grant:
      owners: [acme]
`

func TestAnIssuerSigningInFromAProxysAssertionLoads(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, edgeYAML(assertionEdge)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	o, plain := cfg.Server.Edge.OIDC[0], cfg.Server.Edge.OIDC[1]
	if o.Assertion == nil || o.Assertion.Header != "Cf-Access-Jwt-Assertion" || o.Assertion.Cookie != "" ||
		!o.LinkGitHub {
		t.Errorf("issuer = %+v, assertion %+v", o, o.Assertion)
	}
	if plain.Assertion == nil || plain.Assertion.Cookie != "CF_Authorization" || plain.LinkGitHub {
		t.Errorf("the plain issuer = %+v, assertion %+v", plain, plain.Assertion)
	}
}

// AN ASSERTION IS READ FROM A HEADER THE PROXY ADDS, never one the edge reads for
// itself or one of its own cookies; an issuer signs people in one way; and a
// link needs the sign-in App a GitHub account is proved through. Each rule is
// held in both directions.
func TestTheEdgeRefusesAnAssertionItCouldConfuse(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, from, to, want string
	}{
		{"no header", "      header: Cf-Access-Jwt-Assertion\n      cookie: CF_Authorization",
			"      cookie: CF_Authorization", "assertion.header must be the name"},
		{"a header with a space", "header: Cf-Access-Jwt-Assertion", "header: \"Cf Access\"",
			"assertion.header must be the name"},
		{"the Authorization header", "header: Cf-Access-Jwt-Assertion", "header: authorization",
			"is a header the edge reads for itself"},
		{"the CSRF header", "header: Cf-Access-Jwt-Assertion", "header: X-Billet-Csrf",
			"is a header the edge reads for itself"},
		{"the Cookie header", "header: Cf-Access-Jwt-Assertion", "header: Cookie",
			"is a header the edge reads for itself"},
		{"the Content-Type header", "header: Cf-Access-Jwt-Assertion", "header: content-type",
			"is a header the edge reads for itself"},
		{"the Transfer-Encoding header", "header: Cf-Access-Jwt-Assertion", "header: Transfer-Encoding",
			"is a header the edge reads for itself"},
		{"the Expect header", "header: Cf-Access-Jwt-Assertion", "header: expect",
			"is a header the edge reads for itself"},
		{"a proxy's own credential header", "header: Cf-Access-Jwt-Assertion", "header: proxy-AUTHORIZATION",
			"is a header the edge reads for itself"},
		{"the MCP session header", "header: Cf-Access-Jwt-Assertion", "header: mcp-SESSION-id",
			"is a header the edge reads for itself"},
		{"an MCP header named nowhere else", "header: Cf-Access-Jwt-Assertion", "header: Mcp-Method",
			"is a header the edge reads for itself"},
		{"an MCP parameter header", "header: Cf-Access-Jwt-Assertion", "header: MCP-Param-Name",
			"is a header the edge reads for itself"},
		{"the event stream's resume header", "header: Cf-Access-Jwt-Assertion", "header: last-event-id",
			"is a header the edge reads for itself"},
		{"a header that only begins like MCP's", "header: Cf-Access-Jwt-Assertion", "header: Mcpx-Assertion", ""},
		{"a cookie for an issuer whose people link", "      header: Cf-Access-Jwt-Assertion\n    link_github",
			"      header: Cf-Access-Jwt-Assertion\n      cookie: CF_Authorization\n    link_github",
			"assertion.cookie and link_github are both set"},
		{"another header", "header: Cf-Access-Jwt-Assertion", "header: X-Goog-Iap-Jwt-Assertion", ""},
		{"no cookie", "      cookie: CF_Authorization\n", "", ""},
		{"a cookie that is not a name", "cookie: CF_Authorization", "cookie: \"CF;Authorization\"",
			"assertion.cookie must be a cookie's name"},
		{"the session cookie", "cookie: CF_Authorization", "cookie: billet-session",
			"is a name the edge's own cookies use"},
		{"the session cookie's secure name", "cookie: CF_Authorization", "cookie: __Host-Billet-Session",
			"is a name the edge's own cookies use"},
		{"a client beside the assertion", "    link_github: true\n",
			"    link_github: true\n    client_id: billet-web\n    client_secret_env: BILLET_OIDC_SECRET\n",
			"assertion and client_id are both set"},
		{"a link without the sign-in App",
			"github:\n  client_id: Iv23liExample\n  client_secret_file: /etc/billet/signin-client-secret\n", "",
			"link_github needs server.edge.github"},
		{"no link without the sign-in App",
			"github:\n  client_id: Iv23liExample\n  client_secret_file: /etc/billet/signin-client-secret\n" +
				"oidc:\n  - name: access\n    issuer: https://acme.cloudflareaccess.com\n" +
				"    audience: 4714c1358e65fe4b408ad6d432a5f878f08194bdb4752441fd56faefa9b2b6f2\n" +
				"    assertion:\n      header: Cf-Access-Jwt-Assertion\n    link_github: true\n",
			"oidc:\n  - name: access\n    issuer: https://acme.cloudflareaccess.com\n" +
				"    audience: 4714c1358e65fe4b408ad6d432a5f878f08194bdb4752441fd56faefa9b2b6f2\n" +
				"    assertion:\n      header: Cf-Access-Jwt-Assertion\n", ""},
		{"a link from an issuer with no assertion",
			"    assertion:\n      header: Cf-Access-Jwt-Assertion\n    link_github", "    link_github", ""},
	} {
		if !strings.Contains(assertionEdge, tc.from) {
			t.Fatalf("%s: the good block has changed, so this edit tests nothing", tc.name)
		}

		_, err := Load(writeConfig(t, edgeYAML(strings.Replace(assertionEdge, tc.from, tc.to, 1))))
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v; want one saying %q", tc.name, err, tc.want)
		}
	}
}

// TWO ISSUERS MAY NOT SHARE A NAME OR AN ISSUER, since a route and a token's iss
// each pick exactly one.
func TestTwoIssuersMayNotBeOne(t *testing.T) {
	t.Parallel()

	second := "  - name: corp\n    issuer: https://other.example.com\n    audience: billet\n" +
		"    grant:\n      owners: [acme]\n"
	sameIssuer := "  - name: other\n    issuer: https://idp.example.com/realms/ci\n    audience: billet\n" +
		"    grant:\n      owners: [acme]\n"

	for name, tc := range map[string]struct{ extra, want string }{
		"a shared name":   {second, "is given to two issuers"},
		"a shared issuer": {sameIssuer, "is named twice"},
	} {
		if _, err := Load(writeConfig(t, edgeYAML(goodEdge+tc.extra))); err == nil ||
			!strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want one saying %q", name, err, tc.want)
		}
	}
}

// A REPOSITORY TARGET SERVES ITS ONE REPOSITORY, so a grant may name it and not
// its owner.
func TestARepositoryTargetIsServedAlone(t *testing.T) {
	t.Parallel()

	block := "listen: 127.0.0.1:8443\npublic_url: https://billet.example.com\noidc:\n" +
		"  - name: corp\n    issuer: https://idp.example.com\n    audience: billet\n    grant:\n"

	for name, tc := range map[string]struct{ grant, want string }{
		"the repository":         {"      repositories: [someone/tool]\n", ""},
		"its owner":              {"      owners: [someone]\n", "not an organisation this deployment serves whole"},
		"another of its owner's": {"      repositories: [someone/other]\n", "which this deployment does not serve"},
	} {
		yaml := strings.Replace(edgeYAML(block+tc.grant), "  org: acme\n", "  repository: someone/tool\n", 1)
		if !strings.Contains(yaml, "repository: someone/tool") {
			t.Fatal("the base config has changed, so this edit tests nothing")
		}

		_, err := Load(writeConfig(t, yaml))
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v; want one saying %q", name, err, tc.want)
		}
	}
}

// A CREDENTIAL WRITTEN WHERE ITS NAME BELONGS IS REFUSED AND NEVER REPEATED: the
// secret in place of a variable's name, and a password in the public URL.
func TestARefusalNeverQuotesACredential(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ from, to, secret string }{
		"a secret as the variable": {"client_secret_env: BILLET_OIDC_SECRET",
			"client_secret_env: 0123abcd:s3cr3t", "s3cr3t"},
		"a password in the public url": {"public_url: https://Billet.Example.com",
			"public_url: https://alice:s3cr3t@billet.example.com", "s3cr3t"},
		"a password in an issuer": {"issuer: https://idp.example.com/realms/ci",
			"issuer: https://alice:s3cr3t@idp.example.com", "s3cr3t"},
	} {
		if !strings.Contains(goodEdge, tc.from) {
			t.Fatalf("%s: the good block has changed, so this edit tests nothing", name)
		}
		_, err := Load(writeConfig(t, edgeYAML(strings.Replace(goodEdge, tc.from, tc.to, 1))))
		if err == nil {
			t.Fatalf("%s: loaded", name)
		}
		if strings.Contains(err.Error(), tc.secret) {
			t.Errorf("%s: the refusal repeats the credential: %v", name, err)
		}
	}
}

// THE AUTHORISATION SERVER IS ASKED FOR, BOUNDED, AND ONLY WITH GITHUB SIGN-IN
// (#517): a token acts for a person by GitHub's id for them.
func TestEdgeTokensAreBoundedAndNeedGitHubSignIn(t *testing.T) {
	t.Parallel()

	withTokens := func(block string) string { return goodEdge + block }

	cfg, err := Load(writeConfig(t, edgeYAML(goodEdge)))
	if err != nil || cfg.Server.Edge.Tokens != nil {
		t.Fatalf("an edge that names no tokens has %+v, %v", cfg.Server.Edge.Tokens, err)
	}

	cfg, err = Load(writeConfig(t, edgeYAML(withTokens("tokens: {}\n"))))
	if err != nil || cfg.Server.Edge.Tokens.Lifetime() != DefaultTokenRefreshLifetime {
		t.Fatalf("tokens with no lifetime: %v, %v", cfg.Server.Edge.Tokens, err)
	}

	cfg, err = Load(writeConfig(t, edgeYAML(withTokens("tokens:\n  refresh_lifetime: 48h\n"))))
	if err != nil || cfg.Server.Edge.Tokens.Lifetime() != 48*time.Hour {
		t.Fatalf("tokens of 48h: %v, %v", cfg.Server.Edge.Tokens, err)
	}

	for _, tc := range []struct{ name, block, want string }{
		{"under an hour", "tokens:\n  refresh_lifetime: 30m\n", "must be between 1h0m0s and 2160h0m0s"},
		{"past ninety days", "tokens:\n  refresh_lifetime: 2161h\n", "must be between"},
		{"not a duration", "tokens:\n  refresh_lifetime: a month\n", "is not a Go duration"},
	} {
		_, err := Load(writeConfig(t, edgeYAML(withTokens(tc.block))))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want one saying %q", tc.name, err, tc.want)
		}
	}

	signIn := "github:\n  client_id: Iv23liExample\n  client_secret_file: /etc/billet/signin-client-secret\n"
	if !strings.Contains(goodEdge, signIn) {
		t.Fatal("the good block has changed, so this edit tests nothing")
	}
	issuerOnly := strings.Replace(goodEdge, signIn, "", 1)
	if _, err := Load(writeConfig(t, edgeYAML(issuerOnly))); err != nil {
		t.Fatalf("an edge with an issuer alone: %v", err)
	}
	if _, err := Load(writeConfig(t, edgeYAML(issuerOnly+"tokens: {}\n"))); err == nil ||
		!strings.Contains(err.Error(), "server.edge.tokens needs server.edge.github") {
		t.Errorf("tokens without GitHub sign-in: %v", err)
	}
}

// APPLICATIONS' QUOTAS TAKE THE BUILT-IN VALUES WHERE NONE IS WRITTEN, and a
// written one is held below zero, past billet's bound and past its own ceiling,
// each in both directions. An edge that names no applications has none.
func TestEdgeApplicationsQuotasAreBounded(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, edgeYAML(goodEdge)))
	if err != nil || cfg.Server.Edge.Applications != nil {
		t.Fatalf("an edge that names no applications has %+v, %v", cfg.Server.Edge.Applications, err)
	}
	var none *EdgeApplicationsConfig
	if none.EffectiveDefaults() != DefaultApplicationQuotas || none.EffectiveCeilings() != DefaultApplicationCeilings {
		t.Error("no block does not take the built-in quotas")
	}

	cfg, err = Load(writeConfig(t, edgeYAML(goodEdge+"applications: {}\n")))
	if err != nil || cfg.Server.Edge.Applications == nil {
		t.Fatalf("an empty applications block read as %+v, %v; want one that turns keys on", cfg.Server.Edge.Applications, err)
	}
	if cfg.Server.Edge.Applications.EffectiveDefaults() != DefaultApplicationQuotas ||
		cfg.Server.Edge.Applications.EffectiveCeilings() != DefaultApplicationCeilings {
		t.Fatalf("an empty applications block: %+v, %v", cfg.Server.Edge.Applications, err)
	}

	cfg, err = Load(writeConfig(t, edgeYAML(goodEdge+
		"applications:\n  defaults:\n    concurrent_sessions: 20\n  ceilings:\n    concurrent_sessions: 20\n")))
	if err != nil {
		t.Fatalf("a default at its ceiling: %v", err)
	}
	a := cfg.Server.Edge.Applications
	if d := a.EffectiveDefaults(); d.ConcurrentSessions != 20 || d.Contexts != DefaultApplicationQuotas.Contexts {
		t.Errorf("defaults read as %+v", d)
	}
	if c := a.EffectiveCeilings(); c.ConcurrentSessions != 20 || c.SessionsPerMinute != 600 {
		t.Errorf("ceilings read as %+v", c)
	}

	if _, err := Load(writeConfig(t, edgeYAML(goodEdge+
		"applications:\n  ceilings:\n    contexts: 10000000\n    sessions_per_minute: 60000\n"))); err != nil {
		t.Errorf("ceilings at billet's bound: %v", err)
	}

	for _, tc := range []struct{ name, block, want string }{
		{"a negative default", "applications:\n  defaults:\n    contexts: -1\n",
			"defaults.contexts is -1; it must be positive"},
		{"a negative ceiling", "applications:\n  ceilings:\n    sessions_per_minute: -5\n",
			"ceilings.sessions_per_minute is -5"},
		{"a ceiling past billet's bound", "applications:\n  ceilings:\n    concurrent_sessions: 100001\n",
			"ceilings.concurrent_sessions is 100001; it may be at most 100000"},
		{"a default past its written ceiling", "applications:\n  ceilings:\n    concurrent_sessions: 4\n",
			"defaults.concurrent_sessions is 5, past its ceiling of 4"},
		{"a default past the built-in ceiling", "applications:\n  defaults:\n    sessions_per_minute: 601\n",
			"defaults.sessions_per_minute is 601, past its ceiling of 600"},
	} {
		_, err := Load(writeConfig(t, edgeYAML(goodEdge+tc.block)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want one saying %q", tc.name, err, tc.want)
		}
	}
}
