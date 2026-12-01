package webauth

import (
	"net/http"
	"strings"
	"time"
)

// The cookies a preview origin holds. The session's is set on the preview's own host,
// never on the control plane's, and the control plane's cookies never reach a preview:
// they are on another site, and the edge strips any a request carries. The hand-off's is
// the proof that the browser redeeming a hand-off code is the one that asked for it.
const (
	previewCookie = "billet-preview"
	handoffCookie = "billet-preview-handoff"
)

// HandoffLife is how long a browser has to finish a hand-off it began.
const HandoffLife = 2 * time.Minute

// FrontDoorCookies are cookies a front end before the edge sets for itself, which reach
// no guest. One list, so another front end is added to it deliberately (ADR-040).
var FrontDoorCookies = []string{"CF_Authorization", "CF_AppSession"}

// FrontDoorHeaderPrefixes are the prefixes of request headers a front end before the edge
// attaches, its credentials and what it says of the person, which reach no guest (ADR-040).
var FrontDoorHeaderPrefixes = []string{"Cf-Access-"}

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

// PreviewToken is the preview session token a request presents, false for none, and for
// one that is not exactly one well-formed cookie.
func (c Cookies) PreviewToken(r *http.Request) (Secret, bool) {
	return c.read(r, previewCookie)
}

// HandoffID is the name a hand-off's cookie is told apart by, from the hash of its secret:
// each hand-off a browser begins is its own cookie, so one tab's redemption never clears
// another's.
func HandoffID(proof string) string {
	if len(proof) < handoffIDLen {
		return proof
	}

	return proof[:handoffIDLen]
}

const handoffIDLen = 16

// Handoff is the cookie a preview origin sets on a browser it sends to be authorised,
// holding a secret whose hash the hand-off code is bound to. HttpOnly, so a guest's script,
// which can see the code in a URL, cannot read it.
func (c Cookies) Handoff(secret Secret) *http.Cookie {
	return &http.Cookie{Name: c.name(handoffCookie + "-" + HandoffID(secret.Hash())), Value: secret.Reveal(), //nolint:gosec // G124: Secure follows the public origin, http only on loopback, which config allows nowhere else
		Path: "/", MaxAge: int(HandoffLife.Seconds()), Secure: c.Secure, HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

// ClearHandoff is the cookie of the hand-off whose proof is proof, cleared.
func (c Cookies) ClearHandoff(proof string) *http.Cookie {
	return &http.Cookie{Name: c.name(handoffCookie + "-" + HandoffID(proof)), Value: "", Path: "/", MaxAge: -1, //nolint:gosec // G124: Secure follows the public origin, http only on loopback, which config allows nowhere else
		Secure: c.Secure, HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

// HandoffSecret is the secret of the hand-off whose proof is proof, false for none.
func (c Cookies) HandoffSecret(r *http.Request, proof string) (Secret, bool) {
	return c.read(r, handoffCookie+"-"+HandoffID(proof))
}

// BilletCookie says name is a cookie of billet's own, in either form, or a front
// end's: what a preview strips before a request reaches a guest, and drops from what a
// guest answers.
func BilletCookie(name string) bool {
	for _, base := range []string{sessionCookie, csrfCookie, signInCookie, previewCookie, handoffCookie} {
		if name == base || name == hostPrefix+base {
			return true
		}
	}

	// A HAND-OFF'S COOKIE IS NAMED FOR ITS TRANSACTION, so it is known by its prefix.
	if strings.HasPrefix(strings.TrimPrefix(name, hostPrefix), handoffCookie+"-") {
		return true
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

// StripFrontDoor deletes every header a front end before the edge attaches, and the
// session's CSRF header, which carries the parent session's secret.
func StripFrontDoor(h http.Header) {
	for name := range h {
		for _, prefix := range FrontDoorHeaderPrefixes {
			if strings.HasPrefix(http.CanonicalHeaderKey(name), prefix) {
				delete(h, name)
			}
		}
	}

	delete(h, http.CanonicalHeaderKey(CSRFHeader))
}

// SetCookieName is the name a Set-Cookie value sets.
func SetCookieName(v string) string {
	name, _, _ := strings.Cut(v, "=")

	return strings.TrimSpace(name)
}

// FilterSetCookies drops every Set-Cookie in h that sets one of billet's names.
func FilterSetCookies(h http.Header) {
	values := h.Values("Set-Cookie")
	if len(values) == 0 {
		return
	}

	h.Del("Set-Cookie")

	for _, v := range values {
		if !BilletCookie(SetCookieName(v)) {
			h.Add("Set-Cookie", v)
		}
	}
}
