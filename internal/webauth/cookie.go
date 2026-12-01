package webauth

import (
	"errors"
	"net/http"
	"strings"
	"time"
)

// The cookies the edge sets. On an https origin each carries the __Host- prefix,
// which a browser accepts only with Secure, Path=/ and no Domain, so neither can
// be set by another host or path; a loopback http origin, the one exception the
// configuration admits, gets the bare names.
const (
	sessionCookie = "billet-session"
	csrfCookie    = "billet-csrf"
	signInCookie  = "billet-signin"
	hostPrefix    = "__Host-"
)

// CSRFHeader is the header a cookie-authenticated mutation carries its
// session's CSRF token in. A form or a link from another site cannot set it.
const CSRFHeader = "X-Billet-CSRF"

// Cookies builds and reads the edge's cookies for one public origin.
type Cookies struct {
	// Secure is whether the public origin is https.
	Secure bool
}

func (c Cookies) name(base string) string {
	if c.Secure {
		return hostPrefix + base
	}

	return base
}

// Session is the session cookie for token, set at now and lasting until expires.
//
// SameSite=Lax, not Strict: Strict would leave a person signed out on every link
// into the app from elsewhere, a GitHub notification included, and a Lax cookie
// is still not sent on another site's POST. What stops a forged mutation is the
// Origin check and the CSRF token, which every mutation needs (ADR-017).
func (c Cookies) Session(token Secret, now, expires time.Time) *http.Cookie {
	return &http.Cookie{Name: c.name(sessionCookie), Value: token.Reveal(), Path: "/", Expires: expires, //nolint:gosec // G124: Secure follows the public origin, http only on loopback, which config allows nowhere else
		MaxAge: max(int(expires.Sub(now).Seconds()), 1), Secure: c.Secure, HttpOnly: true,
		SameSite: http.SameSiteLaxMode}
}

// ClearSession is the cookie that removes the session cookie.
func (c Cookies) ClearSession() *http.Cookie {
	return &http.Cookie{Name: c.name(sessionCookie), Value: "", Path: "/", MaxAge: -1, Secure: c.Secure, //nolint:gosec // G124: Secure follows the public origin, http only on loopback, which config allows nowhere else
		HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

// SessionToken is the session token a request presents, false for none, and for
// one that is not exactly one well-formed cookie.
func (c Cookies) SessionToken(r *http.Request) (Secret, bool) {
	return c.read(r, sessionCookie)
}

// SessionPresented says the request carries any cookie of the session's name,
// well formed or not: a credential was presented, and what it is decides
// whether the request is refused as unauthenticated or as carrying two.
func (c Cookies) SessionPresented(r *http.Request) bool {
	return len(presented(r, c.name(sessionCookie))) > 0
}

// OriginIs says the request's one Origin header is the public origin.
func OriginIs(r *http.Request, origin string) bool {
	got := r.Header.Values("Origin")

	return len(got) == 1 && got[0] != "" && got[0] != "null" && strings.EqualFold(got[0], origin)
}

// CSRF is the cookie that hands a session's CSRF token to the app, set beside
// the session cookie and lasting as long. It is the one cookie the app's own
// script may read, which is what makes it the app's to send back in
// CSRFHeader; another site can neither read it nor set the header, and the
// ledger keeps only its hash, bound to the session it was issued with.
func (c Cookies) CSRF(token Secret, now, expires time.Time) *http.Cookie {
	return &http.Cookie{Name: c.name(csrfCookie), Value: token.Reveal(), Path: "/", Expires: expires, //nolint:gosec // G124: not HttpOnly on purpose, the app reads it to send X-Billet-CSRF; Secure follows the origin
		MaxAge: max(int(expires.Sub(now).Seconds()), 1), Secure: c.Secure, HttpOnly: false,
		SameSite: http.SameSiteLaxMode}
}

// CSRFToken is the CSRF cookie a request presents, false for none, and for one
// that is not exactly one well-formed cookie.
func (c Cookies) CSRFToken(r *http.Request) (Secret, bool) {
	return c.read(r, csrfCookie)
}

// ClearCSRF removes the CSRF cookie.
func (c Cookies) ClearCSRF() *http.Cookie {
	return &http.Cookie{Name: c.name(csrfCookie), Value: "", Path: "/", MaxAge: -1, Secure: c.Secure, //nolint:gosec // G124: not HttpOnly on purpose, the app reads it to send X-Billet-CSRF; Secure follows the origin
		SameSite: http.SameSiteLaxMode}
}

// SignIn is the short-lived cookie holding a sign-in's state, Lax so the
// redirect back from GitHub or the issuer carries it.
func (c Cookies) SignIn(value string, lifetime time.Duration) *http.Cookie {
	return &http.Cookie{Name: c.name(signInCookie), Value: value, Path: "/", MaxAge: int(lifetime.Seconds()), //nolint:gosec // G124: Secure follows the public origin, http only on loopback, which config allows nowhere else
		Secure: c.Secure, HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

// ClearSignIn removes the sign-in cookie.
func (c Cookies) ClearSignIn() *http.Cookie {
	return &http.Cookie{Name: c.name(signInCookie), Value: "", Path: "/", MaxAge: -1, Secure: c.Secure, //nolint:gosec // G124: Secure follows the public origin, http only on loopback, which config allows nowhere else
		HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

// SignInState is the sign-in cookie's value, false for none.
func (c Cookies) SignInState(r *http.Request) (string, bool) {
	v, ok := c.read(r, signInCookie)

	return v.Reveal(), ok
}

// read is the one cookie named base. TWO OF THEM is refused, never resolved by
// order: a browser sends every cookie whose path matches, and a second one with
// the same name is what a cookie planted by a sibling path or host looks like.
func (c Cookies) read(r *http.Request, base string) (Secret, bool) {
	found := presented(r, c.name(base))
	if len(found) != 1 || !cookieValue(found[0]) {
		return "", false
	}

	return Secret(found[0]), true
}

// cookieValue says v is a cookie's value as RFC 6265 writes one, its quotes
// taken off: not empty, and nothing but the octets a value may hold. A value
// that is not one is a cookie presented and not read.
func cookieValue(v string) bool {
	if v == "" {
		return false
	}
	for i := range len(v) {
		b := v[i]
		if b <= 0x20 || b >= 0x7f || b == '"' || b == ',' || b == ';' || b == '\\' {
			return false
		}
	}

	return true
}

// presented is the value of every cookie named name the request carries, read
// from its Cookie headers themselves. NOT r.Cookies(): it drops a pair it judges
// malformed, and every pair past its limit on how many it parses, so a session
// cookie hidden among enough filler, or beside a malformed one, would go
// uncounted and a request carrying two credentials pass as carrying one.
func presented(r *http.Request, name string) []string {
	var found []string
	for _, line := range r.Header.Values("Cookie") {
		for pair := range strings.SplitSeq(line, ";") {
			// ONLY A SPACE OR A TAB IS TRIMMED, as RFC 6265 writes the separators: a
			// name another host set with a no-break space before it is not this
			// cookie, and strings.TrimSpace would make it one.
			k, v, _ := strings.Cut(strings.Trim(pair, " \t"), "=")
			if strings.Trim(k, " \t") != name {
				continue
			}
			v = strings.Trim(v, " \t")
			if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
				v = v[1 : len(v)-1]
			}
			found = append(found, v)
		}
	}

	return found
}

// AssertionFound is what a request carries of an identity-aware proxy's token.
type AssertionFound int

// The three things a request can carry of an assertion.
const (
	// AssertionNone is no assertion: the request did not come through the proxy,
	// or the proxy added none.
	AssertionNone AssertionFound = iota
	// AssertionOne is exactly one, which is still only a claim until it verifies.
	AssertionOne
	// AssertionUnreadable is one presented in a way that cannot be read as one:
	// the header twice, or empty, or with no header the cookie twice or
	// malformed. Nothing is asked of anyone for it.
	AssertionUnreadable
)

// Assertion is the token an identity-aware proxy put on a request: the header's
// one value, or when the request carries no such header and cookie is named, the
// one cookie of that name.
//
// THE HEADER WINS AND IS NEVER MIXED WITH THE COOKIE: a proxy sets the header on
// every request it lets through, while a cookie is whatever the browser holds, a
// sibling host's planted one included, so the cookie is read only when no header
// came at all. Two of either is refused, never resolved by order, as the edge's
// own cookies are; and so is one value holding a comma, which is how an
// intermediary folds two field lines into one (a token never holds one).
func Assertion(r *http.Request, header, cookie string) (string, AssertionFound) {
	if values := r.Header.Values(header); len(values) > 0 {
		if len(values) != 1 || strings.TrimSpace(values[0]) == "" || strings.Contains(values[0], ",") {
			return "", AssertionUnreadable
		}

		return strings.TrimSpace(values[0]), AssertionOne
	}

	if cookie == "" {
		return "", AssertionNone
	}

	found := presented(r, cookie)
	switch {
	case len(found) == 0:
		return "", AssertionNone
	case len(found) != 1 || !cookieValue(found[0]):
		return "", AssertionUnreadable
	}

	return found[0], AssertionOne
}

// Errors a mutation is refused with.
var (
	ErrNoOrigin    = errors.New("the request carries no Origin header")
	ErrWrongOrigin = errors.New("the request's Origin is not this control plane's")
	ErrNoCSRF      = errors.New("the request carries no " + CSRFHeader + " header")
	ErrWrongCSRF   = errors.New("the request's " + CSRFHeader + " is not its session's")
)

// CheckMutation is the browser rule every cookie-authenticated mutation passes
// (ADR-017): the Origin is the public origin, exactly, and the CSRF token is
// the session's own. A missing header is refused as surely as a wrong one.
func CheckMutation(r *http.Request, origin, csrfHash string) error {
	got := r.Header.Values("Origin")
	switch {
	case len(got) == 0 || got[0] == "" || got[0] == "null":
		return ErrNoOrigin
	case len(got) != 1 || !strings.EqualFold(got[0], origin):
		return ErrWrongOrigin
	}

	token := r.Header.Values(http.CanonicalHeaderKey(CSRFHeader))
	switch {
	case len(token) == 0 || token[0] == "":
		return ErrNoCSRF
	case len(token) != 1 || !SameHash(HashOf(token[0]), csrfHash):
		return ErrWrongCSRF
	}

	return nil
}
