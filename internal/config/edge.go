package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// EdgeConfig is the control plane's edge (ADR-035): the one listener a browser
// or a program reaches it on, which serves sign-in and the API. Absent, nothing
// is served: there is no default address.
type EdgeConfig struct {
	// Listen is the address the edge binds. A literal loopback address unless
	// AllowRemote is set, as server.metrics: a name is refused because the bind
	// resolves it again.
	Listen string `yaml:"listen"`
	// AllowRemote admits a non-loopback Listen, which then needs TLS.
	AllowRemote bool `yaml:"allow_remote,omitempty"`
	// PublicURL is the origin people and programs reach the edge at, scheme and
	// host and port only: https, or http on a loopback host for a browser on the
	// same machine. The sign-in redirect, the cookies and the Origin check are all
	// pinned to it, and a request's own Host header is never trusted for any of
	// them.
	PublicURL string `yaml:"public_url"`
	// TLS is the certificate the edge serves. Required on a non-loopback Listen;
	// on loopback it may be absent, for a TLS-terminating proxy on this host.
	TLS *EdgeTLSConfig `yaml:"tls,omitempty"`
	// SessionLifetime is how long a signed-in session lasts at most, a Go
	// duration between 5m and 168h; absent, 12h.
	SessionLifetime string `yaml:"session_lifetime,omitempty"`
	// AuthorizationRecheck is how long what a person may see is trusted before it
	// is read again from GitHub, a Go duration between 30s and the session's
	// lifetime; absent, 5m.
	AuthorizationRecheck string `yaml:"authorization_recheck,omitempty"`
	// GitHub signs people in with the deployment's sign-in App (ADR-036).
	GitHub *EdgeGitHubConfig `yaml:"github,omitempty"`
	// OIDC names the issuers whose tokens the edge accepts, and through which it
	// may sign people in.
	OIDC []EdgeOIDCIssuer `yaml:"oidc,omitempty"`
	// Previews is the domain workspaces' previews are served on, each port of each
	// workspace an origin of its own (ADR-040). Absent, no preview is served.
	Previews *EdgePreviewsConfig `yaml:"previews,omitempty"`
	// Tokens turns on the edge's own authorisation server and its MCP endpoint
	// (#517): a person signed in with GitHub approves a client (billet's command
	// line, or an MCP client), which then holds bearer tokens billet minted that act
	// on that person's own workspaces. Absent, none of its routes exist.
	Tokens *EdgeTokensConfig `yaml:"tokens,omitempty"`
	// Applications turns on applications' keys at the edge (#1025, ADR-044): a
	// program an operator registered with `billet applications` presents a key of
	// its own as a bearer token. Absent, such a key is a bearer token nobody
	// vouches for, and no route changes.
	Applications *EdgeApplicationsConfig `yaml:"applications,omitempty"`
}

// EdgeApplicationsConfig is what an application's quotas start at and how far an
// operator may raise them.
type EdgeApplicationsConfig struct {
	// Defaults are a new application's quotas; absent members take the built-in
	// ones.
	Defaults EdgeApplicationQuotas `yaml:"defaults,omitempty"`
	// Ceilings are the most any application's quotas may be set to; absent members
	// take the built-in ones.
	Ceilings EdgeApplicationQuotas `yaml:"ceilings,omitempty"`
}

// EdgeApplicationQuotas are an application's three quotas, zero meaning the
// built-in value.
type EdgeApplicationQuotas struct {
	Contexts           int `yaml:"contexts,omitempty"`
	ConcurrentSessions int `yaml:"concurrent_sessions,omitempty"`
	SessionsPerMinute  int `yaml:"sessions_per_minute,omitempty"`
}

// The built-in quotas of an application, the ceilings an operator may raise them
// to, and the bounds no configuration may pass.
var (
	DefaultApplicationQuotas   = EdgeApplicationQuotas{Contexts: 1000, ConcurrentSessions: 5, SessionsPerMinute: 30}
	DefaultApplicationCeilings = EdgeApplicationQuotas{Contexts: 100_000, ConcurrentSessions: 1000,
		SessionsPerMinute: 600}
	maxApplicationCeilings = EdgeApplicationQuotas{Contexts: 10_000_000, ConcurrentSessions: 100_000,
		SessionsPerMinute: 60_000}
)

// or is q with each zero member taken from fallback.
func (q EdgeApplicationQuotas) or(fallback EdgeApplicationQuotas) EdgeApplicationQuotas {
	if q.Contexts == 0 {
		q.Contexts = fallback.Contexts
	}
	if q.ConcurrentSessions == 0 {
		q.ConcurrentSessions = fallback.ConcurrentSessions
	}
	if q.SessionsPerMinute == 0 {
		q.SessionsPerMinute = fallback.SessionsPerMinute
	}

	return q
}

// EffectiveDefaults is a new application's quotas: the configured ones, the
// built-in where none is written, and the built-in throughout on a nil block.
func (a *EdgeApplicationsConfig) EffectiveDefaults() EdgeApplicationQuotas {
	if a == nil {
		return DefaultApplicationQuotas
	}

	return a.Defaults.or(DefaultApplicationQuotas)
}

// EffectiveCeilings is the most an application's quotas may be set to, as
// EffectiveDefaults reads the defaults.
func (a *EdgeApplicationsConfig) EffectiveCeilings() EdgeApplicationQuotas {
	if a == nil {
		return DefaultApplicationCeilings
	}

	return a.Ceilings.or(DefaultApplicationCeilings)
}

// EdgeTokensConfig is the edge's authorisation server.
type EdgeTokensConfig struct {
	// RefreshLifetime is how long a client's approval lasts before the person
	// approves it again, a Go duration between 1h and 2160h; absent, 720h. An
	// access token lives an hour whatever this says.
	RefreshLifetime string `yaml:"refresh_lifetime,omitempty"`
}

// EdgeTLSConfig is the certificate and key files the edge serves.
type EdgeTLSConfig struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

// EdgeGitHubConfig is the sign-in App's user authorisation: its client id, and
// where its client secret is read from. The secret is a credential, so it is
// named here and never written here.
type EdgeGitHubConfig struct {
	ClientID         string `yaml:"client_id"`
	ClientSecretEnv  string `yaml:"client_secret_env,omitempty"`
	ClientSecretFile string `yaml:"client_secret_file,omitempty"`
}

// EdgeOIDCIssuer is one OpenID Connect issuer the edge trusts, and what a
// person or program it vouches for may see. It is generic: billet names no
// provider.
type EdgeOIDCIssuer struct {
	// Name is how the edge's routes and its refusals name the issuer.
	Name string `yaml:"name"`
	// Issuer is the issuer's identifier, compared byte for byte with a token's
	// iss and the base its discovery document is read from: https.
	Issuer string `yaml:"issuer"`
	// Audience is what a token's aud must contain.
	Audience string `yaml:"audience"`
	// ClientID and the client secret are only for signing people in through the
	// issuer in a browser; a program's bearer token needs neither.
	ClientID         string `yaml:"client_id,omitempty"`
	ClientSecretEnv  string `yaml:"client_secret_env,omitempty"`
	ClientSecretFile string `yaml:"client_secret_file,omitempty"`
	// RequiredClaim, when set, is a claim a token must carry with this value: a
	// string equal to it, or a list holding it.
	RequiredClaim *EdgeClaim `yaml:"required_claim,omitempty"`
	// Assertion, when set, signs a person in from the token an identity-aware
	// proxy in front of the edge puts on every request it lets through, rather
	// than through the issuer's own sign-in page; a session it starts is held to
	// a matching token on every later request. It and a client are exclusive.
	Assertion *EdgeAssertion `yaml:"assertion,omitempty"`
	// LinkGitHub lets a person this issuer signed in link their GitHub account
	// through the sign-in App, once, so they count as that GitHub person where
	// billet decides by GitHub identity. Needs server.edge.github.
	LinkGitHub bool `yaml:"link_github,omitempty"`
	// Grant is what every subject this issuer vouches for may see.
	Grant EdgeGrant `yaml:"grant"`
}

// EdgeAssertion is where an identity-aware proxy puts its token: a request
// header, and optionally a cookie read when the header is absent.
type EdgeAssertion struct {
	Header string `yaml:"header"`
	Cookie string `yaml:"cookie,omitempty"`
}

// EdgeClaim is one claim and the value it must carry.
type EdgeClaim struct {
	Name  string `yaml:"name"`
	Value string `yaml:"value"`
}

// EdgeGrant is a static grant: whole organisations the deployment serves, and
// single repositories it serves. Anything finer is not the core's.
type EdgeGrant struct {
	Owners       []string `yaml:"owners,omitempty"`
	Repositories []string `yaml:"repositories,omitempty"`
}

// The edge's defaults and bounds.
const (
	DefaultSessionLifetime      = 12 * time.Hour
	DefaultAuthorizationRecheck = 5 * time.Minute

	minSessionLifetime      = 5 * time.Minute
	maxSessionLifetime      = 168 * time.Hour
	minAuthorizationRecheck = 30 * time.Second

	DefaultTokenRefreshLifetime = 720 * time.Hour
	minTokenRefreshLifetime     = time.Hour
	maxTokenRefreshLifetime     = 2160 * time.Hour
)

// Lifetime is how long a client's approval lasts, the default when none
// is written. Valid only after Validate.
func (t *EdgeTokensConfig) Lifetime() time.Duration {
	d, err := durationOr(t.RefreshLifetime, DefaultTokenRefreshLifetime)
	if err != nil {
		return DefaultTokenRefreshLifetime
	}

	return d
}

// Lifetime is the session lifetime, the default when none is written. Valid
// only after Validate.
func (e *EdgeConfig) Lifetime() time.Duration {
	d, err := durationOr(e.SessionLifetime, DefaultSessionLifetime)
	if err != nil {
		return DefaultSessionLifetime
	}

	return d
}

// Recheck is how long an authorisation is trusted before it is read again, the
// default when none is written. Valid only after Validate.
func (e *EdgeConfig) Recheck() time.Duration {
	d, err := durationOr(e.AuthorizationRecheck, DefaultAuthorizationRecheck)
	if err != nil {
		return DefaultAuthorizationRecheck
	}

	return d
}

// Origin is PublicURL as a browser writes an Origin header: the scheme, the
// host lower-cased and the port, with no path. Valid only after Validate.
func (e *EdgeConfig) Origin() string {
	u, err := url.Parse(e.PublicURL)
	if err != nil {
		return ""
	}

	return u.Scheme + "://" + strings.ToLower(u.Host)
}

// Secure says the public origin is https, so the edge marks its cookies Secure.
// A loopback http origin is the one exception the configuration admits.
func (e *EdgeConfig) Secure() bool { return strings.HasPrefix(e.Origin(), "https://") }

// ServedScope is what the deployment serves, as the edge authorises against it:
// the organisations it serves whole, and the single repositories it serves,
// each lower-cased as GitHub compares names.
func (c *Config) ServedScope() ([]string, []string) {
	var owners, repositories []string
	for _, t := range c.GitHubTargets() {
		if t.IsRepository() {
			repositories = append(repositories, strings.ToLower(t.Repository))
			continue
		}
		owners = append(owners, strings.ToLower(t.Org))
	}
	slices.Sort(owners)
	slices.Sort(repositories)

	return slices.Compact(owners), slices.Compact(repositories)
}

// validateEdge checks server.edge.
func (c *Config) validateEdge() []error {
	if c.Server == nil || c.Server.Edge == nil {
		return nil
	}

	e := c.Server.Edge

	var errs []error

	errs = append(errs, e.listenErrors(c)...)
	errs = append(errs, e.publicURLErrors()...)

	lifetime, err := durationOr(e.SessionLifetime, DefaultSessionLifetime)
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("server.edge.session_lifetime: %w", err))
	case lifetime < minSessionLifetime || lifetime > maxSessionLifetime:
		errs = append(errs, fmt.Errorf("server.edge.session_lifetime is %s; it must be between %s and %s",
			lifetime, minSessionLifetime, maxSessionLifetime))
	}

	recheck, err := durationOr(e.AuthorizationRecheck, DefaultAuthorizationRecheck)
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("server.edge.authorization_recheck: %w", err))
	case recheck < minAuthorizationRecheck:
		errs = append(errs, fmt.Errorf("server.edge.authorization_recheck is %s; it must be at least %s, "+
			"since each recheck asks GitHub on the person's behalf", recheck, minAuthorizationRecheck))
	case lifetime > 0 && recheck > lifetime:
		errs = append(errs, fmt.Errorf("server.edge.authorization_recheck is %s, longer than the session's "+
			"lifetime of %s, so what a person may see would never be read again", recheck, lifetime))
	}

	if e.GitHub == nil && len(e.OIDC) == 0 {
		errs = append(errs, errors.New("server.edge names neither github nor an oidc issuer, so nobody could "+
			"sign in and every request would be refused; name the sign-in App under github, an issuer under "+
			"oidc, or remove server.edge"))
	}

	if g := e.GitHub; g != nil {
		if g.ClientID == "" || strings.ContainsAny(g.ClientID, " \t\r\n/:") {
			errs = append(errs, errors.New("server.edge.github.client_id must be the sign-in App's client id, "+
				"as its settings page shows it"))
		}
		errs = append(errs, secretSourceErrors("server.edge.github", g.ClientSecretEnv, g.ClientSecretFile)...)
	}

	errs = append(errs, c.oidcErrors(e.OIDC, e.GitHub != nil)...)
	errs = append(errs, e.previewErrors()...)
	errs = append(errs, e.tokensErrors()...)
	errs = append(errs, e.applicationsErrors()...)

	return errs
}

// applicationsErrors checks server.edge.applications: no quota below zero, no
// ceiling past what billet bounds, and no default past its ceiling.
func (e *EdgeConfig) applicationsErrors() []error {
	a := e.Applications
	if a == nil {
		return nil
	}

	defaults, ceilings := a.EffectiveDefaults(), a.EffectiveCeilings()

	var errs []error
	for _, q := range []struct {
		name                string
		writtenD, writtenC  int
		def, ceil, mostCeil int
	}{
		{"contexts", a.Defaults.Contexts, a.Ceilings.Contexts, defaults.Contexts, ceilings.Contexts,
			maxApplicationCeilings.Contexts},
		{"concurrent_sessions", a.Defaults.ConcurrentSessions, a.Ceilings.ConcurrentSessions,
			defaults.ConcurrentSessions, ceilings.ConcurrentSessions, maxApplicationCeilings.ConcurrentSessions},
		{"sessions_per_minute", a.Defaults.SessionsPerMinute, a.Ceilings.SessionsPerMinute,
			defaults.SessionsPerMinute, ceilings.SessionsPerMinute, maxApplicationCeilings.SessionsPerMinute},
	} {
		switch {
		case q.writtenD < 0:
			errs = append(errs, fmt.Errorf("server.edge.applications.defaults.%s is %d; it must be positive", q.name,
				q.writtenD))
		case q.writtenC < 0:
			errs = append(errs, fmt.Errorf("server.edge.applications.ceilings.%s is %d; it must be positive", q.name,
				q.writtenC))
		case q.ceil > q.mostCeil:
			errs = append(errs, fmt.Errorf("server.edge.applications.ceilings.%s is %d; it may be at most %d",
				q.name, q.ceil, q.mostCeil))
		case q.def > q.ceil:
			errs = append(errs, fmt.Errorf("server.edge.applications.defaults.%s is %d, past its ceiling of %d; "+
				"raise ceilings.%s or lower the default", q.name, q.def, q.ceil, q.name))
		}
	}

	return errs
}

// tokensErrors checks server.edge.tokens: a lifetime in bounds, and the GitHub
// sign-in it needs, since a token acts for a person by GitHub's id for them.
func (e *EdgeConfig) tokensErrors() []error {
	t := e.Tokens
	if t == nil {
		return nil
	}

	var errs []error

	if e.GitHub == nil {
		errs = append(errs, errors.New("server.edge.tokens needs server.edge.github: a token acts on its "+
			"person's own workspaces, which are theirs by GitHub's id for them, and only GitHub sign-in proves "+
			"one"))
	}

	lifetime, err := durationOr(t.RefreshLifetime, DefaultTokenRefreshLifetime)
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("server.edge.tokens.refresh_lifetime: %w", err))
	case lifetime < minTokenRefreshLifetime || lifetime > maxTokenRefreshLifetime:
		errs = append(errs, fmt.Errorf("server.edge.tokens.refresh_lifetime is %s; it must be between %s and %s",
			lifetime, minTokenRefreshLifetime, maxTokenRefreshLifetime))
	}

	return errs
}

// listenErrors checks the edge's address: well formed, loopback unless remote
// was asked for, TLS on anything that is not loopback, and no other listener's
// socket.
func (e *EdgeConfig) listenErrors(c *Config) []error {
	addr := e.Listen

	if addr != strings.TrimSpace(addr) {
		return []error{fmt.Errorf("server.edge.listen %q has whitespace around it, which the bind would not "+
			"accept; write the address alone", addr)}
	}
	if err := validateHostPort("server.edge.listen", addr); err != nil {
		return []error{err}
	}

	var errs []error

	loopback := literalLoopback(addr)

	switch {
	case !loopback && !e.AllowRemote:
		errs = append(errs, fmt.Errorf("server.edge.listen is %q, which is not a loopback address (127.0.0.1 or "+
			"[::1]; a name such as localhost is not accepted, because the bind resolves it again). Set "+
			"server.edge.allow_remote to serve sign-in and the API off this machine", addr))
	case !loopback && e.TLS == nil:
		errs = append(errs, fmt.Errorf("server.edge.listen is %q, off this machine, and server.edge.tls is not "+
			"set: sessions and tokens would cross the network in the clear. Name a certificate and key under "+
			"server.edge.tls, or bind loopback behind a proxy that terminates TLS", addr))
	}

	if t := e.TLS; t != nil {
		for field, path := range map[string]string{"cert_file": t.CertFile, "key_file": t.KeyFile} {
			if path == "" || !filepath.IsAbs(path) {
				errs = append(errs, fmt.Errorf("server.edge.tls.%s must be an absolute path: the service's "+
					"working directory is not what an operator is looking at", field))
			}
		}
	}

	others := map[string]string{"server.listen": c.Server.Listen, "server.bootstrap_listen": c.Server.BootstrapListen}
	if c.Server.Metrics != nil {
		others["server.metrics.listen"] = c.Server.Metrics.Listen
	}
	if c.Node != nil && c.Node.Cache != nil {
		others["node.cache.listen"] = c.Node.Cache.Listen
	}
	if c.Node != nil && c.Node.Metrics != nil {
		others["node.metrics.listen"] = c.Node.Metrics.Listen
	}
	for _, key := range slices.Sorted(maps.Keys(others)) {
		other := strings.TrimSpace(others[key])
		if other != "" && addressesOverlap(addr, other) {
			errs = append(errs, fmt.Errorf("server.edge.listen is %q and %s is %q, which are the same socket; "+
				"give the edge a port of its own", addr, key, other))
		}
	}

	return errs
}

// publicURLErrors checks the public origin: an absolute URL that is an origin
// and nothing more, https unless its host is loopback.
func (e *EdgeConfig) publicURLErrors() []error {
	const field = "server.edge.public_url"

	if e.PublicURL == "" {
		return []error{fmt.Errorf("%s is required: the sign-in redirect, the cookies and the Origin check are "+
			"pinned to it, never to what a request says its host is", field)}
	}

	// NOT REPEATED WHEN IT HOLDS AN @: what sits before one in a URL is a user and
	// a password, and a refusal must not print a credential somebody pasted.
	shown := strconv.Quote(e.PublicURL)
	if strings.Contains(e.PublicURL, "@") {
		shown = "(not repeated: it holds an @, which may be a credential)"
	}

	u, err := url.Parse(e.PublicURL)
	if err != nil || !u.IsAbs() || u.Hostname() == "" {
		return []error{fmt.Errorf("%s %s is not an absolute URL such as https://billet.example.com", field, shown)}
	}

	var errs []error

	host := u.Hostname()
	ip := net.ParseIP(host)
	loopbackHost := strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())

	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && loopbackHost:
	case u.Scheme == "http":
		errs = append(errs, fmt.Errorf("%s %s is http on a host that is not this machine: a browser would send "+
			"its session in the clear and refuse the Secure cookie. Use https", field, shown))
	default:
		errs = append(errs, fmt.Errorf("%s %s must be https (or http on a loopback host)", field, shown))
	}

	// AN ORIGIN, AS A BROWSER WRITES ONE IN ITS ORIGIN HEADER, OR NOTHING: that
	// header has no user, path, query or fragment, never names the scheme's
	// default port, and writes an address one way, so anything else would match
	// no request and refuse every mutation.
	if u.User != nil || (u.EscapedPath() != "" && u.EscapedPath() != "/") || strings.ContainsAny(e.PublicURL, "?#") {
		errs = append(errs, fmt.Errorf("%s %s must be an origin alone (scheme, host and port): the edge serves "+
			"at the root of it, and a path, query, fragment or user would not reach a browser's Origin header",
			field, shown))
	}

	errs = append(errs, originHostErrors(field, shown, u, ip)...)

	return errs
}

// numericEnd says host's last label is a number (decimal, or hex with 0x), which a browser
// reads as an IPv4 address and writes in its own four-part form.
func numericEnd(host string) bool {
	last := host[strings.LastIndex(host, ".")+1:]
	if last == "" {
		return false
	}

	if l := strings.ToLower(last); strings.HasPrefix(l, "0x") {
		return strings.Trim(l[2:], "0123456789abcdef") == ""
	}

	return strings.Trim(last, "0123456789") == ""
}

// originHostErrors refuses a host or port a browser would write differently in
// its Origin header, or that nobody can reach.
func originHostErrors(field, shown string, u *url.URL, ip net.IP) []error {
	var errs []error

	host := u.Hostname()
	switch {
	case strings.IndexFunc(host, func(r rune) bool { return r > 0x7e }) >= 0:
		errs = append(errs, fmt.Errorf("%s %s names a host outside ASCII, which a browser writes in another form "+
			"(punycode); write that form", field, shown))
	case ip == nil && strings.IndexFunc(host, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '-'
	}) >= 0:
		errs = append(errs, fmt.Errorf("%s %s names a host with a character other than a letter, a digit, a dot "+
			"or a hyphen", field, shown))
	case ip == nil && numericEnd(host):
		errs = append(errs, fmt.Errorf("%s %s names a host ending in a number that is not an address written "+
			"as a browser writes one (four parts, as 127.0.0.1)", field, shown))
	case strings.Contains(host, "%"):
		errs = append(errs, fmt.Errorf("%s %s names an address with a zone, which no browser origin carries", field,
			shown))
	case strings.HasSuffix(host, "."):
		errs = append(errs, fmt.Errorf("%s %s ends its host in a dot; write the name without it", field, shown))
	case ip != nil && ip.IsUnspecified():
		errs = append(errs, fmt.Errorf("%s %s names an unspecified address, which nobody can reach", field, shown))
	case ip != nil && ip.String() != host:
		errs = append(errs, fmt.Errorf("%s %s writes its address in a form a browser does not; write %s", field,
			shown, ip.String()))
	}

	port := u.Port()
	if port == "" {
		// AN EMPTY PORT (a host ending in a colon) a browser leaves out of its origin.
		if strings.HasSuffix(u.Host, ":") {
			errs = append(errs, fmt.Errorf("%s %s ends its host in a colon with no port; leave the colon out",
				field, shown))
		}

		return errs
	}

	n, err := strconv.Atoi(port)
	switch {
	case err != nil || !validPort(port):
		errs = append(errs, fmt.Errorf("%s %s has a port that is not a number from 1 to 65535 written plainly",
			field, shown))
	case (u.Scheme == "https" && n == 443) || (u.Scheme == "http" && n == 80):
		errs = append(errs, fmt.Errorf("%s %s names its scheme's default port, which a browser leaves out of "+
			"its Origin header; leave it out too", field, shown))
	}

	return errs
}

// oidcErrors checks each issuer and its grant against what the deployment
// serves; withGitHub says the sign-in App is configured, which a link needs.
// maxIssuer is the longest issuer URL the edge trusts, in characters.
const maxIssuer = 255

func (c *Config) oidcErrors(issuers []EdgeOIDCIssuer, withGitHub bool) []error {
	var errs []error

	names, ids := map[string]bool{}, map[string]bool{}
	servedOwners, servedRepos := c.ServedScope()

	for i := range issuers {
		o := &issuers[i]
		where := fmt.Sprintf("server.edge.oidc[%d]", i)

		if !alertName.MatchString(o.Name) {
			errs = append(errs, fmt.Errorf("%s: name must be a letter or digit followed by at most 63 of "+
				"letters, digits, `.`, `_` and `-`", where))
		} else if names[o.Name] {
			errs = append(errs, fmt.Errorf("%s: name %q is given to two issuers", where, o.Name))
		}
		names[o.Name] = true

		// THE ISSUER IS COMPARED BYTE FOR BYTE WITH iss, so a character the parser
		// drops (an empty query or fragment) is refused rather than normalised: it
		// would name an issuer no token can match. Not quoted, for the same reason
		// public_url is not when it may hold a user.
		//
		// AT MOST 255 CHARACTERS: the ledger indexes a person's sessions by their
		// issuer and subject, and PostgreSQL bounds an index entry; an issuer's URL
		// is far shorter in practice.
		u, err := url.Parse(o.Issuer)
		switch {
		case utf8.RuneCountInString(o.Issuer) > maxIssuer:
			errs = append(errs, fmt.Errorf("%s: issuer is longer than %d characters", where, maxIssuer))
		case err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
			strings.ContainsAny(o.Issuer, "?#@") || strings.Contains(u.Hostname(), "%") || !validPort(u.Port()):
			errs = append(errs, fmt.Errorf("%s: issuer must be an https URL with a host, an optional port and "+
				"path, and no user, query or fragment, exactly as the issuer's tokens write iss", where))
		case ids[o.Issuer]:
			errs = append(errs, fmt.Errorf("%s: issuer %q is named twice", where, o.Issuer))
		}
		ids[o.Issuer] = true

		if strings.TrimSpace(o.Audience) == "" || o.Audience != strings.TrimSpace(o.Audience) {
			errs = append(errs, fmt.Errorf("%s: audience is required, and is what a token's aud must contain",
				where))
		}

		switch {
		case o.ClientID == "" && (o.ClientSecretEnv != "" || o.ClientSecretFile != ""):
			errs = append(errs, fmt.Errorf("%s: a client secret is named without a client_id", where))
		case o.ClientID != "" && o.ClientID == o.Audience:
			// ONE VALUE FOR BOTH WOULD MAKE A BROWSER'S ID TOKEN A BEARER TOKEN and a
			// program's access token a sign-in: the two are told apart by their aud.
			errs = append(errs, fmt.Errorf("%s: client_id and audience are the same; a browser's ID token "+
				"and a program's token are told apart by their audience, so the two must differ", where))
		case o.ClientID != "":
			errs = append(errs, secretSourceErrors(where, o.ClientSecretEnv, o.ClientSecretFile)...)
		}

		if r := o.RequiredClaim; r != nil && (strings.TrimSpace(r.Name) == "" || r.Value == "") {
			errs = append(errs, fmt.Errorf("%s: required_claim needs both a name and a value", where))
		}

		if a := o.Assertion; a != nil {
			errs = append(errs, assertionErrors(where, a)...)
			if o.ClientID != "" {
				errs = append(errs, fmt.Errorf("%s: assertion and client_id are both set; an issuer signs people "+
					"in from the proxy's assertion or through its own sign-in page, never both", where))
			}
			// THE HEADER ALONE FOR AN ISSUER WHOSE PEOPLE LINK GITHUB: a cookie is
			// whatever the browser holds, a sibling host's planted one included, and one
			// naming its planter, on a request that did not come through the proxy, would
			// sign the browser's person in as the planter, whose link they then made.
			if a.Cookie != "" && o.LinkGitHub {
				errs = append(errs, fmt.Errorf("%s: assertion.cookie and link_github are both set; an issuer whose "+
					"people link GitHub reads the proxy's token from the header alone, which only the proxy sets, "+
					"so remove assertion.cookie", where))
			}
		}

		if o.LinkGitHub && !withGitHub {
			errs = append(errs, fmt.Errorf("%s: link_github needs server.edge.github, the sign-in App a person "+
				"proves their GitHub account through", where))
		}

		errs = append(errs, grantErrors(where, o.Grant, servedOwners, servedRepos)...)
	}

	return errs
}

// httpToken is a header or cookie name as RFC 9110 and RFC 6265 write one.
var httpToken = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// headersBilletReads are the headers the edge reads for itself, or that frame or
// hop the request (Go's server answers an Expect it does not know with 417
// before any handler runs), which a proxy's assertion must not be named as: one
// header cannot be two things, and a form a person posts needs its Content-Type.
var headersBilletReads = []string{"Authorization", "Connection", "Content-Length", "Content-Type", "Cookie",
	"Expect", "Host", "Keep-Alive", "Origin", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "TE",
	"Trailer", "Transfer-Encoding", "Upgrade", "X-Billet-CSRF",
	// WHAT THE MCP ENDPOINT READS, which would otherwise be handed the token, and
	// quote it in a refusal, or be refused for want of the media types it needs;
	// every Mcp- header besides, by reservedHeaderPrefixes.
	"Accept", "Last-Event-ID"}

// reservedHeaderPrefixes are the prefixes of every header a proxy's assertion may
// not be named as, compared without case: the MCP endpoint reads, and quotes in
// its refusals, any header of its own protocol.
var reservedHeaderPrefixes = []string{"mcp-"}

// assertionErrors checks where a proxy's assertion is read from: a header that
// is a token and none the edge reads for itself, and a cookie, if named, that is
// a token and none of the edge's own.
func assertionErrors(where string, a *EdgeAssertion) []error {
	var errs []error

	switch {
	case !httpToken.MatchString(a.Header):
		errs = append(errs, fmt.Errorf("%s: assertion.header must be the name of the request header the proxy "+
			"puts its token in, such as Cf-Access-Jwt-Assertion", where))
	case slices.ContainsFunc(headersBilletReads, func(h string) bool { return strings.EqualFold(h, a.Header) }),
		slices.ContainsFunc(reservedHeaderPrefixes, func(p string) bool {
			return strings.HasPrefix(strings.ToLower(a.Header), p)
		}):
		errs = append(errs, fmt.Errorf("%s: assertion.header %s is a header the edge reads for itself; name the "+
			"header the proxy adds", where, a.Header))
	}

	if a.Cookie != "" {
		lower := strings.ToLower(a.Cookie)
		switch {
		case !httpToken.MatchString(a.Cookie):
			errs = append(errs, fmt.Errorf("%s: assertion.cookie must be a cookie's name", where))
		case strings.HasPrefix(lower, "billet-") || strings.HasPrefix(lower, "__host-billet-"):
			errs = append(errs, fmt.Errorf("%s: assertion.cookie %s is a name the edge's own cookies use", where,
				a.Cookie))
		}
	}

	return errs
}

// grantErrors refuses a grant that is empty or names what the deployment does
// not serve: a grant can only narrow what is served, never widen it.
func grantErrors(where string, g EdgeGrant, servedOwners, servedRepos []string) []error {
	if len(g.Owners) == 0 && len(g.Repositories) == 0 {
		return []error{fmt.Errorf("%s: grant names no owner and no repository, so every subject it vouched "+
			"for would see nothing", where)}
	}

	var errs []error

	for _, owner := range g.Owners {
		if !slices.Contains(servedOwners, strings.ToLower(owner)) {
			errs = append(errs, fmt.Errorf("%s: grant.owners names %q, which is not an organisation this "+
				"deployment serves whole; name its repositories under grant.repositories instead", where, owner))
		}
	}

	for _, repo := range g.Repositories {
		owner, _, ok := SplitRepository(repo)
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("%s: grant.repositories names %q, which is not owner/name", where, repo))
		case !slices.Contains(servedOwners, strings.ToLower(owner)) &&
			!slices.Contains(servedRepos, strings.ToLower(repo)):
			errs = append(errs, fmt.Errorf("%s: grant.repositories names %q, which this deployment does not "+
				"serve", where, repo))
		}
	}

	return errs
}

// secretSourceErrors checks where a credential is read from: exactly one of an
// environment variable's name and an absolute file, and never the credential
// itself, which is refused without being quoted.
func secretSourceErrors(where, env, file string) []error {
	switch {
	case env == "" && file == "":
		return []error{fmt.Errorf("%s: one of client_secret_env and client_secret_file is required; the secret "+
			"is a credential, so it is read from the environment or a file and never written here", where)}
	case env != "" && file != "":
		return []error{fmt.Errorf("%s: client_secret_env and client_secret_file are both set; name one", where)}
	case env != "" && !envVarName.MatchString(env):
		// NOT QUOTED: the likeliest mistake is the secret itself.
		return []error{fmt.Errorf("%s: client_secret_env is not a legal environment variable name; write the "+
			"name of the variable holding the secret, and keep the secret out of the config", where)}
	case env == "" && !filepath.IsAbs(file):
		return []error{fmt.Errorf("%s: client_secret_file must be an absolute path: the service's working "+
			"directory is not what an operator is looking at", where)}
	}

	return nil
}

// durationOr parses a Go duration, or answers fallback for none written.
func durationOr(s string, fallback time.Duration) (time.Duration, error) {
	if s == "" {
		return fallback, nil
	}

	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%q is not a Go duration such as 12h or 90m", s)
	}

	return d, nil
}

// validPort says an explicit port is a number from 1 to 65535 written plainly,
// or that none was written.
func validPort(port string) bool {
	if port == "" {
		return true
	}

	n, err := strconv.Atoi(port)

	return err == nil && n >= 1 && n <= 65535 && port == strconv.Itoa(n)
}
