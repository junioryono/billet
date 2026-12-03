package webauth

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Kind is how a request's person or program was authenticated.
type Kind string

// The ways a request is authenticated (ADR-036).
const (
	// KindGitHub is a person signed in with the deployment's sign-in App.
	KindGitHub Kind = "github"
	// KindOIDC is a person or program a configured issuer vouched for.
	KindOIDC Kind = "oidc"
	// KindApplication is a program an operator registered, by one of its keys
	// (#1025): no person, and never counted as one.
	KindApplication Kind = "application"
)

// IssuerApplication is the Issuer of an application's principal.
const IssuerApplication = "application"

// Principal is who a request is for. The zero value is nobody.
type Principal struct {
	Kind Kind
	// Issuer is "github" for a GitHub person, else the issuer's identifier.
	Issuer string
	// Subject is the GitHub login or the issuer's sub claim; SubjectID GitHub's
	// numeric user id, empty for an issuer's subject.
	Subject     string
	SubjectID   string
	DisplayName string
	// SessionID is the session the request presented, empty for a bearer token.
	SessionID string
	// LinkedID and LinkedLogin are the GitHub account an issuer's subject linked
	// (ADR-036), GitHub's decimal id and login, empty for none and for a GitHub
	// person, who is themselves.
	LinkedID    string
	LinkedLogin string
	// TokenID is the grant a billet-minted token names, empty for anything else.
	// A token acts for the GitHub person who approved it, so Kind is KindGitHub.
	TokenID string
	// ApplicationID and KeyID are the application and the key of a request an
	// application's key authenticated (KindApplication), empty for anything else.
	// Its Subject is the application's name and its Issuer IssuerApplication. What
	// it acts on is scoped by ApplicationID alone, never by anything the request
	// says.
	ApplicationID string
	KeyID         string
}

// GitHubID is GitHub's numeric id for the GitHub person a request counts as: a
// GitHub person's own, or the account an issuer's subject linked. False for
// anybody else, an unlinked issuer's subject and a session from before ids were
// kept included; never a guess at one.
func (p Principal) GitHubID() (int64, bool) {
	switch p.Kind {
	case KindGitHub:
		return githubID(p.SubjectID)
	case KindOIDC:
		return githubID(p.LinkedID)
	}

	return 0, false
}

// GitHubLogin is the GitHub login of the person GitHubID names, false whenever
// GitHubID is: a GitHub sign-in's subject, or the login an issuer's subject
// linked. Read it rather than Subject, which is an issuer's own name for anyone
// else.
func (p Principal) GitHubLogin() (string, bool) {
	if _, ok := p.GitHubID(); !ok {
		return "", false
	}

	login := p.Subject
	if p.Kind == KindOIDC {
		login = p.LinkedLogin
	}

	return login, login != ""
}

// githubID is a GitHub id as a session keeps it: a positive decimal written
// plainly, and nothing else.
func githubID(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}

	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != s {
		return 0, false
	}

	return n, true
}

// Scope is what a principal may see: whole organisations and single
// repositories, each lower-cased as GitHub compares names. The zero value sees
// nothing, which is what every unknown answer becomes.
type Scope struct {
	owners       map[string]bool
	repositories map[string]bool
}

// NewScope is a scope of owners seen whole and single repositories.
func NewScope(owners, repositories []string) Scope {
	s := Scope{owners: map[string]bool{}, repositories: map[string]bool{}}
	for _, o := range owners {
		if o = strings.ToLower(strings.TrimSpace(o)); o != "" {
			s.owners[o] = true
		}
	}
	for _, r := range repositories {
		if owner, name, ok := strings.Cut(strings.ToLower(strings.TrimSpace(r)), "/"); ok && owner != "" &&
			name != "" && !strings.Contains(name, "/") {
			s.repositories[owner+"/"+name] = true
		}
	}

	return s
}

// Sees says the scope covers repo, owner/name. An empty or malformed name is
// seen by nobody: a job whose repository was never recorded is no one's to see.
func (s Scope) Sees(repo string) bool {
	owner, name, ok := strings.Cut(strings.ToLower(repo), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return false
	}

	return s.owners[owner] || s.repositories[owner+"/"+name]
}

// Empty says the scope sees nothing.
func (s Scope) Empty() bool { return len(s.owners) == 0 && len(s.repositories) == 0 }

// Owners is the owners seen whole, sorted.
func (s Scope) Owners() []string { return sortedKeys(s.owners) }

// Repositories is the single repositories seen, sorted.
func (s Scope) Repositories() []string { return sortedKeys(s.repositories) }

// Within is the part of s the served scope covers: an owner only if it is served
// whole, a repository only if its owner is served whole or it is served itself.
// A grant can therefore never reach past what the deployment serves.
func (s Scope) Within(served Scope) Scope {
	out := Scope{owners: map[string]bool{}, repositories: map[string]bool{}}
	for o := range s.owners {
		if served.owners[o] {
			out.owners[o] = true
		}
	}
	for r := range s.repositories {
		if served.Sees(r) {
			out.repositories[r] = true
		}
	}

	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)

	return out
}

// Grant is what one authenticated request may do: who it is for, what they may
// see, until when, and a context that ends when the grant stops holding.
//
// AUTHORISATION LASTS AS LONG AS IT HOLDS, NOT AS LONG AS A CONNECTION DOES
// (ADR-017): a request's context derives from its grant's, so a revocation, an
// expiry or a changed scope ends every request and stream it authorised.
type Grant struct {
	Principal Principal
	ExpiresAt time.Time
	// Resource is the one resource a billet-minted token was approved for (an
	// origin's /mcp or /api/v1), and Scopes what it was approved to do there, or
	// what an application's key carries; both empty for a session or an issuer's
	// token, which is the person themselves.
	Resource string
	Scopes   []string

	mu     sync.Mutex
	scope  Scope
	done   context.Context //nolint:containedctx // the authorisation's life, which every request it allows derives from (ADR-017)
	cancel context.CancelFunc
}

// NewGrant is a grant that holds until End, ExpiresAt or the end of ctx, which is
// the edge's own life, whichever is first.
func NewGrant(ctx context.Context, p Principal, scope Scope, expiresAt time.Time) *Grant {
	done, cancel := context.WithDeadline(ctx, expiresAt)

	return &Grant{Principal: p, ExpiresAt: expiresAt, scope: scope, done: done, cancel: cancel}
}

// NewApplicationGrant is a grant for an application's key: it permits the key's
// scopes and nothing else. A zero expiresAt is a key made with no expiry, whose
// grant holds until it is ended (a revocation, the edge stopping).
func NewApplicationGrant(ctx context.Context, p Principal, scopes []string, expiresAt time.Time) *Grant {
	var (
		done   context.Context
		cancel context.CancelFunc
	)
	if expiresAt.IsZero() {
		done, cancel = context.WithCancel(ctx)
	} else {
		done, cancel = context.WithDeadline(ctx, expiresAt)
	}

	return &Grant{Principal: p, ExpiresAt: expiresAt, Scopes: slices.Clone(scopes), done: done, cancel: cancel}
}

// NewTokenGrant is a grant for a billet-minted token: NewGrant, bound to the
// resource and scopes the person approved.
func NewTokenGrant(ctx context.Context, p Principal, resource string, scopes []string, expiresAt time.Time,
) *Grant {
	g := NewGrant(ctx, p, Scope{}, expiresAt)
	g.Resource, g.Scopes = resource, slices.Clone(scopes)

	return g
}

// IsToken says the grant is a billet-minted token's.
func (g *Grant) IsToken() bool { return g.Principal.TokenID != "" }

// IsApplication says the grant is an application's key's.
func (g *Grant) IsApplication() bool { return g.Principal.Kind == KindApplication }

// Permits says the grant may do what scope names: a session or an issuer's
// token is its person, and may do whatever the route allows that person; a
// billet-minted token only what it was approved for, and an application's key
// only the scopes it carries.
func (g *Grant) Permits(scope string) bool {
	if !g.IsToken() && !g.IsApplication() {
		return true
	}

	return slices.Contains(g.Scopes, scope)
}

// Scope is what the grant sees now.
func (g *Grant) Scope() Scope {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.scope
}

// Rescope replaces what the grant sees and ends the grant if the new scope sees
// less: a request authorised for a repository the person can no longer see must
// not keep running. It answers whether the grant still holds.
func (g *Grant) Rescope(next Scope) bool {
	// AN ENDED GRANT IS NOT WIDENED BACK INTO HOLDING: what ended it (a
	// revocation, an expiry) decided, and a later scope does not undo that.
	if !g.Holds() {
		return false
	}

	g.mu.Lock()
	narrowed := !covers(next, g.scope)
	g.scope = next
	g.mu.Unlock()

	if narrowed {
		g.End()
	}

	return !narrowed
}

func covers(wide, narrow Scope) bool {
	for o := range narrow.owners {
		if !wide.owners[o] {
			return false
		}
	}
	for r := range narrow.repositories {
		if !wide.Sees(r) {
			return false
		}
	}

	return true
}

// Done is closed when the grant stops holding.
func (g *Grant) Done() <-chan struct{} { return g.done.Done() }

// Holds says the grant has not ended or expired.
func (g *Grant) Holds() bool { return g.done.Err() == nil }

// HoldsAt says the grant holds and its deadline (its own expiry, or the earlier end of what
// it was made under) has not passed by now: the clock decides a deadline before the timer
// that ends the grant has run.
func (g *Grant) HoldsAt(now time.Time) bool {
	if d, ok := g.done.Deadline(); ok && !now.Before(d) {
		return false
	}

	return g.Holds()
}

// End ends the grant and every request that derives from it.
func (g *Grant) End() { g.cancel() }

// Bind is ctx ending when either it or the grant does.
func (g *Grant) Bind(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(g.done, cancel)

	return ctx, func() {
		stop()
		cancel()
	}
}

type grantKey struct{}

// WithGrant is ctx carrying the request's grant.
func WithGrant(ctx context.Context, g *Grant) context.Context {
	return context.WithValue(ctx, grantKey{}, g)
}

// GrantFrom is the grant a request carries. False is a request the edge did not
// authenticate, which every handler refuses.
func GrantFrom(ctx context.Context) (*Grant, bool) {
	g, ok := ctx.Value(grantKey{}).(*Grant)

	return g, ok && g != nil
}
