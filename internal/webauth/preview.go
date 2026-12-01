package webauth

import (
	"net/http"
	"strings"
	"time"
)

// previewCookie is the cookie a preview origin's session is held in. It is set on the
// preview's own host, never on the control plane's, and the control plane's cookies never
// reach a preview: they are on another site, and the edge strips any a request carries.
const previewCookie = "billet-preview"

// FrontDoorCookies are cookies a front end before the edge sets for itself, which reach
// no guest. One list, so another front end is added to it deliberately (ADR-040).
var FrontDoorCookies = []string{"CF_Authorization"}

// FrontDoorHeaders are request headers a front end before the edge attaches as its own
// credentials, which reach no guest (ADR-040).
var FrontDoorHeaders = []string{"Cf-Access-Jwt-Assertion", "Cf-Access-Client-Id", "Cf-Access-Client-Secret"}

// Preview is the cookie that holds a preview session's token on its preview origin,
// lasting until expires. HttpOnly, so the preview's own script cannot read it.
func (c Cookies) Preview(token Secret, expires time.Time) *http.Cookie {
	return &http.Cookie{Name: c.name(previewCookie), Value: token.Reveal(), Path: "/", Expires: expires, //nolint:gosec // G124: Secure follows the public origin, http only on loopback, which config allows nowhere else
		Secure: c.Secure, HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

// ClearPreview is the preview cookie, cleared.
func (c Cookies) ClearPreview() *http.Cookie {
	return &http.Cookie{Name: c.name(previewCookie), Value: "", Path: "/", MaxAge: -1, Secure: c.Secure, //nolint:gosec // G124: Secure follows the public origin, http only on loopback, which config allows nowhere else
		HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

// PreviewToken is the preview session token a request presents, false for none, and
// for one that is not exactly one well-formed cookie.
func (c Cookies) PreviewToken(r *http.Request) (Secret, bool) {
	return c.read(r, previewCookie)
}

// BilletCookie says name is a cookie of billet's own, in either form, or a front
// end's: what a preview strips before a request reaches a guest, and drops from what a
// guest answers.
func BilletCookie(name string) bool {
	for _, base := range []string{sessionCookie, csrfCookie, signInCookie, previewCookie} {
		if name == base || name == hostPrefix+base {
			return true
		}
	}

	for _, front := range FrontDoorCookies {
		if name == front {
			return true
		}
	}

	return false
}

// StripCookies is the request's Cookie headers with every cookie BilletCookie names
// taken out and the rest kept in their order, as one header, or none when nothing is
// left.
func StripCookies(h http.Header) {
	var kept []string

	for _, line := range h.Values("Cookie") {
		for pair := range strings.SplitSeq(line, ";") {
			pair = strings.Trim(pair, " \t")
			if pair == "" {
				continue
			}

			name, _, _ := strings.Cut(pair, "=")
			if BilletCookie(strings.Trim(name, " \t")) {
				continue
			}

			kept = append(kept, pair)
		}
	}

	h.Del("Cookie")

	if len(kept) > 0 {
		h.Set("Cookie", strings.Join(kept, "; "))
	}
}
