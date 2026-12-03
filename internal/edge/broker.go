package edge

import (
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/webauth"
)

// THE OAUTH CALLBACK BROKER (ADR-040). An application in a workspace signs its person in
// with an OAuth provider that redirects to one fixed callback, registered with the
// provider once for every workspace: BrokerCallbackPath on the control plane's origin.
// The application starts its flow through its preview host (brokerStartPath), where the
// edge replaces its state with a ticket bound to the person's session, the workspace, its
// compute, the preview host and the application's callback path; the provider's answer
// reaches the application only once the ticket is used, by that session, while the
// workspace still runs on that compute.

const (
	// BrokerCallbackPath is the broker's callback on the control plane's origin, which an
	// application registers with its provider.
	BrokerCallbackPath = "/previews/oauth/callback"
	// brokerStartPath is where an application on a preview host starts its flow.
	brokerStartPath = "/__billet/oauth/start"
	// brokerTicketLife is how long a sign-in may take at its provider.
	brokerTicketLife = 10 * time.Minute
	// brokerURLBytes bounds the provider's authorisation URL an application names.
	brokerURLBytes = 4096
)

// brokerTicket is one application sign-in on its way through a provider, held by the hash
// of the ticket the provider carries as its state.
type brokerTicket struct {
	host       string
	parentHash string
	workspace  string
	port       uint16
	compute    string
	callback   string
	state      string
	hadState   bool
	expires    time.Time
}

// brokerStart begins an application's sign-in through its provider: to is the provider's
// authorisation URL, whose redirect_uri must be the broker's callback, and callback the
// path on this preview the provider's answer is forwarded to. ps is the preview session
// the request carries.
func (s *Server) brokerStart(w http.ResponseWriter, r *http.Request, ps *previewSession, host string, port uint16,
	workspace string,
) {
	w.Header().Set("Referrer-Policy", "no-referrer")

	// A NAVIGATION ALONE, as the provider's page is one: a page's fetch could otherwise
	// mint tickets in the person's name without the person seeing the provider. And FROM
	// THE PREVIEW ITSELF, where a browser says: a cross-site navigation carries the preview's
	// Lax cookie, and another site would otherwise start sign-ins in the person's name.
	if !topLevelNavigation(r) || r.Method != http.MethodGet {
		http.Error(w, "an application's sign-in is started by a navigation", http.StatusForbidden)

		return
	}

	if site := r.Header.Values("Sec-Fetch-Site"); len(site) > 1 || (len(site) == 1 && site[0] != "same-origin") {
		http.Error(w, "an application's sign-in is started from its own preview", http.StatusForbidden)

		return
	}

	// THE OWNER'S ALONE (#1322): a workspace's guest steers its preview, and could steer a
	// person it is shared with through a provider that approves again without asking, so a
	// sign-in brokered for them would hand their code to a guest that is not theirs.
	if ps.basis != BasisOwner {
		http.Error(w, "an application's sign-in is brokered only for the workspace's owner", http.StatusForbidden)

		return
	}

	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["to"]) != 1 || len(q["callback"]) != 1 {
		http.Error(w, "a sign-in names one provider URL (to) and one callback path", http.StatusBadRequest)

		return
	}

	callback := q.Get("callback")
	if !brokerCallbackPath(callback) {
		http.Error(w, "the callback is a path on this preview, outside /__billet/", http.StatusBadRequest)

		return
	}

	to, state, hadState, why := s.brokerTarget(q.Get("to"))
	if why != "" {
		http.Error(w, why, http.StatusBadRequest)

		return
	}

	// BOUNDED BEFORE ANYTHING IS READ: in all, and for this session's tickets.
	if !s.reserveTicket(ps.parentHash) {
		http.Error(w, "this session holds as many application sign-ins as it may", http.StatusServiceUnavailable)

		return
	}

	published := false
	defer func() {
		if !published {
			s.releaseTicket(ps.parentHash)
		}
	}()

	grant, _, refused := s.sessionByHash(r.Context(), ps.parentHash)
	if refused != nil {
		if refused.status == http.StatusServiceUnavailable {
			http.Error(w, "the preview's session could not be checked just now; try again",
				http.StatusServiceUnavailable)

			return
		}

		s.dropPreview(ps)
		http.SetCookie(w, s.cookies.ClearPreview())
		http.Error(w, "the preview's session has ended; open it again", http.StatusUnauthorized)

		return
	}

	// THE COMPUTE THE TICKET IS BOUND TO is the one the preview is bound to now, the
	// owner authorised again for it.
	b, status := s.bindPreview(r.Context(), ps, grant, port, workspace)
	if b == nil {
		// A PREVIEW SESSION THAT ENDED is forgotten and its cookie cleared, as a
		// preview's request does with one.
		if status == http.StatusUnauthorized {
			s.dropPreview(ps)
			http.SetCookie(w, s.cookies.ClearPreview())
			http.Error(w, "the preview's session has ended; open it again", http.StatusUnauthorized)

			return
		}

		http.Error(w, previewRefusal(status), status)

		return
	}

	// WHAT ARRIVED IS SAID OF THE BINDING, as a proxied request's is: a front end that
	// adds its assertion on this path alone is still a breach.
	s.warnBreaches(r.Header, b)

	ticket, err := webauth.NewSecret()
	if err != nil {
		http.Error(w, "a sign-in could not be started just now", http.StatusServiceUnavailable)

		return
	}

	published = true
	if !s.publishTicket(ticket.Hash(), &brokerTicket{host: host, parentHash: ps.parentHash, workspace: workspace,
		port: port, compute: b.target.Compute, callback: callback, state: state, hadState: hadState,
		expires: s.opts.Now().Add(brokerTicketLife)}) {
		http.Error(w, "the control plane holds as many application sign-ins as it may", http.StatusServiceUnavailable)

		return
	}

	tq := to.Query()
	tq.Set("state", ticket.Reveal())
	to.RawQuery = tq.Encode()

	http.Redirect(w, r, to.String(), http.StatusSeeOther) //nolint:gosec // to is held to brokerTarget's rules: https, off this control plane and the preview domain, its one redirect the broker's callback
}

// brokerTarget is the provider's authorisation URL raw names, and the application's own
// state in it, or why it is refused: an absolute https URL of no user and no fragment, off
// the control plane's origin and the preview domain, whose one redirect_uri is the
// broker's callback, with at most one state and its answer in a redirect's query.
func (s *Server) brokerTarget(raw string) (*url.URL, string, bool, string) {
	if len(raw) > brokerURLBytes {
		return nil, "", false, "the provider's URL is too long"
	}

	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Scheme != "https" || u.Host == "" || u.Opaque != "" || u.User != nil ||
		u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, "", false, "the provider's URL is an absolute https URL with no user and no fragment"
	}

	// A NAME IN ASCII, as a redirect of the edge's own is (redirectHost): a browser maps a
	// host of another script, or a percent-encoded one, to ASCII before it resolves it, so
	// a name that compared unequal here could reach the control plane or a preview.
	if !redirectHost.MatchString(u.Hostname()) {
		return nil, "", false, "the provider's host is named in ASCII letters, digits, hyphens and dots"
	}

	// NEVER THE CONTROL PLANE ITSELF: its own authorisation server would send a billet code
	// to the broker's callback, and the callback to the application.
	if s.ownHost(u) {
		return nil, "", false, "the provider is not this control plane"
	}

	q, err := url.ParseQuery(u.RawQuery)

	switch {
	case err != nil:
		return nil, "", false, "the provider's URL has a query that does not read"
	case len(q["redirect_uri"]) != 1 || q.Get("redirect_uri") != s.opts.Origin+BrokerCallbackPath:
		return nil, "", false, "the provider's URL names the broker's callback, " + s.opts.Origin +
			BrokerCallbackPath + ", as its one redirect_uri"
	case len(q["state"]) > 1:
		return nil, "", false, "the provider's URL names state twice"
	case q.Has("response_mode") && (len(q["response_mode"]) != 1 || q.Get("response_mode") != "query"):
		// A FORM POST CARRIES NO SESSION COOKIE ACROSS SITES, nor does a fragment reach the
		// edge: the broker's answer arrives in a redirect's query, or not at all.
		return nil, "", false, "the provider answers the broker in a redirect's query"
	}

	u.RawQuery = q.Encode()

	return u, q.Get("state"), len(q["state"]) == 1, ""
}

// ownHost says u is to the control plane's own origin, by host and port, or to a name in
// the preview domain, to which neither the broker nor the edge's own authorisation server
// sends anything. A loopback client on another port is not the control plane.
func (s *Server) ownHost(u *url.URL) bool {
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))

	// A HOST A BROWSER READS AS AN ADDRESS (its last label a number) is compared only as the
	// dotted quad a browser writes it: 127.1, 0x7f.0.0.1 and 2130706433 are 127.0.0.1 to a
	// browser, and one that is not written that way is taken as the edge's own, and refused.
	if endsInNumber(host) && !canonicalIPv4(host) {
		return true
	}

	if s.opts.Previews != nil && s.underPreviewDomain(host) {
		return true
	}

	origin, err := url.Parse(s.opts.Origin)
	if err != nil {
		return true
	}

	// THE PORT AS A BROWSER DIALS IT, a number: "0443" is port 443, as a browser reads it.
	// One that is no number is taken as the control plane's, and refused.
	ours, theirs := portOf(origin), portOf(u)

	return strings.EqualFold(strings.TrimSuffix(origin.Hostname(), "."), host) &&
		(ours == theirs || ours < 0 || theirs < 0)
}

// endsInNumber says host's last label is a number, decimal or hexadecimal, which a browser
// then parses as an IPv4 address (the URL Standard's "ends in a number").
func endsInNumber(host string) bool {
	labels := strings.Split(host, ".")
	last := labels[len(labels)-1]

	if hex, ok := strings.CutPrefix(last, "0x"); ok {
		return !strings.ContainsFunc(hex, func(r rune) bool { return !strings.ContainsRune("0123456789abcdef", r) })
	}

	return last != "" && !strings.ContainsFunc(last, func(r rune) bool { return r < '0' || r > '9' })
}

// canonicalIPv4 says host is an IPv4 address written as a browser writes one: four decimal
// numbers of 0 to 255, none with a leading zero.
func canonicalIPv4(host string) bool {
	ip := net.ParseIP(host)

	return ip != nil && ip.To4() != nil && ip.String() == host
}

// portOf is u's port as a number, its scheme's own when it names none, and -1 for one that
// is no number.
func portOf(u *url.URL) int {
	switch {
	case u.Port() != "":
		n, err := strconv.Atoi(u.Port())
		if err != nil {
			return -1
		}

		return n
	case strings.EqualFold(u.Scheme, "http"):
		return 80
	default:
		return 443
	}
}

// brokerCallbackPath says p is a path on a preview the provider's answer may be forwarded
// to: absolute, one slash, no query or fragment, nothing the edge reads as a path of its
// own, and short.
func brokerCallbackPath(p string) bool {
	// THE PATH AS A BROWSER SENDS IT IS THE PATH AS WRITTEN: nothing encoded, which the edge
	// would route decoded, and no dot segment, which a browser resolves away.
	if len(p) > 1024 || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") ||
		strings.ContainsAny(p, "?#\\%") || strings.ContainsFunc(p, func(r rune) bool { return r < 0x21 || r == 0x7f }) {
		return false
	}

	for _, segment := range strings.Split(p, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}

	return !strings.HasPrefix(p, "/__billet/") && p != "/__billet"
}

// brokerCallback is the provider's answer, on the control plane's origin: forwarded to the
// application's callback once the ticket it carries is used, by the session it was minted
// for, while the workspace still runs on the compute it named. A refusal forwards nothing
// and quotes nothing the provider sent.
func (s *Server) brokerCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")

	// EVERY TICKET THE ANSWER NAMES IS SPENT BEFORE IT IS JUDGED, read field by field from
	// the raw query as a hand-off's codes are, so an answer the query parser refuses whole
	// (one past its count of fields, or with a field that does not read) leaves none to try
	// again.
	var spent []*brokerTicket

	for field := range strings.SplitSeq(r.URL.RawQuery, "&") {
		key, value, _ := strings.Cut(field, "=")
		if k, err := url.QueryUnescape(key); err != nil || k != "state" {
			continue
		}

		if state, err := url.QueryUnescape(value); err == nil && state != "" {
			if t, ok := s.takeTicket(webauth.Secret(state).Hash()); ok {
				spent = append(spent, t)
			}
		}
	}

	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["state"]) != 1 {
		http.Error(w, "that is not an answer to an application's sign-in", http.StatusBadRequest)

		return
	}

	t, ok := (*brokerTicket)(nil), len(spent) == 1
	if ok {
		t = spent[0]
	}
	if !ok {
		http.Error(w, "that sign-in is not one this control plane started, or was used", http.StatusForbidden)

		return
	}

	if !s.opts.Now().Before(t.expires) {
		http.Error(w, "that sign-in took too long; start it again", http.StatusForbidden)

		return
	}

	// THE SESSION THAT STARTED IT, by its cookie: refused outright when there is none, never
	// sent to sign in, which would carry the provider's answer along.
	token, ok := s.cookies.SessionToken(r)
	if !ok || token.Hash() != t.parentHash {
		http.Error(w, "this sign-in was started from another session", http.StatusForbidden)

		return
	}

	grant, _, _, refused := s.session(r, token)
	switch {
	case refused != nil && refused.status == http.StatusServiceUnavailable:
		http.Error(w, "the session that started this sign-in could not be checked just now; start it again",
			http.StatusServiceUnavailable)

		return
	case refused != nil:
		http.Error(w, "the session that started this sign-in has ended", http.StatusUnauthorized)

		return
	}

	target, status := s.authorizePreview(r.Context(), grant, t.port, t.workspace)
	switch {
	// THE GRANT STILL HOLDS ONCE THE WORKSPACE IS READ: a revocation or an unlink while the
	// read waited ends the grant and leaves its principal as it was, which would still
	// read as the owner.
	case !grant.Holds():
		http.Error(w, "the session that started this sign-in has ended", http.StatusUnauthorized)

		return
	case status != http.StatusOK:
		http.Error(w, previewRefusal(status), status)

		return
	case target.Basis != BasisOwner:
		// THE OWNER'S STILL: a ticket is only ever minted for the owner's preview session.
		http.Error(w, "an application's sign-in is brokered only for the workspace's owner", http.StatusForbidden)

		return
	case target.Compute != t.compute:
		http.Error(w, "the workspace moved while its application signed in; start it again", http.StatusConflict)

		return
	}

	// THE CODE FLOW'S ANSWER BY NAME AND NOTHING ELSE (#1118, ADR-045): a parameter the
	// authorization code flow does not define never reaches a guest's request target,
	// and one it does is forwarded once or not at all, so the application and anything
	// in front of it cannot read two answers. The application's state is its own, set
	// below from the ticket.
	forward := url.Values{}
	for _, k := range brokeredParameters {
		switch vs := q[k]; {
		case len(vs) > 1:
			http.Error(w, "the provider's answer repeats "+k+"; start the sign-in again", http.StatusBadRequest)

			return
		case len(vs) == 1:
			forward[k] = vs
		}
	}

	if t.hadState {
		forward.Set("state", t.state)
	}

	to := s.opts.Previews.Origin(t.port, t.workspace) + t.callback
	if len(forward) > 0 {
		to += "?" + forward.Encode()
	}

	// AN EMPTY FRAGMENT OF ITS OWN: a redirect without one inherits the fragment the
	// provider's redirect here carried (RFC 9110 section 10.2.2), where a token the
	// guest's script reads from location.hash could sit.
	to += "#"

	http.Redirect(w, r, to, http.StatusSeeOther)
}

// brokeredParameters are what a provider's answer to the code flow carries to an
// application's callback (RFC 6749 section 4.1.2 and 4.1.2.1, and RFC 9207's iss),
// besides the state the edge sets from the ticket.
var brokeredParameters = []string{"code", "error", "error_description", "error_uri", "iss"}

// reserveTicket takes a place for one more of parent's tickets, false when parent's or
// every session's are at their bound.
func (s *Server) reserveTicket(parent string) bool {
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()

	if len(s.previews.tickets)+s.previews.ticketsReserved >= previewHeld {
		return false
	}

	held := s.previews.ticketsInflight[parent]
	for _, t := range s.previews.tickets {
		if t.parentHash == parent {
			held++
		}
	}

	if held >= previewPerParent {
		return false
	}

	s.previews.ticketsInflight[parent]++
	s.previews.ticketsReserved++

	return true
}

// releaseTicket gives back a place reserveTicket took that no ticket was published in.
func (s *Server) releaseTicket(parent string) {
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()

	s.unreserveTicketLocked(parent)
}

func (s *Server) unreserveTicketLocked(parent string) {
	s.previews.ticketsReserved--
	s.previews.ticketsInflight[parent]--

	if s.previews.ticketsInflight[parent] <= 0 {
		delete(s.previews.ticketsInflight, parent)
	}
}

// publishTicket turns parent's reservation into ticket t, held by hash; false when a
// ticket already holds that hash, which a fresh secret never does.
func (s *Server) publishTicket(hash string, t *brokerTicket) bool {
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()

	s.unreserveTicketLocked(t.parentHash)

	if _, ok := s.previews.tickets[hash]; ok {
		return false
	}

	s.previews.tickets[hash] = t

	return true
}

// takeTicket removes and answers the ticket held by hash.
func (s *Server) takeTicket(hash string) (*brokerTicket, bool) {
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()

	t, ok := s.previews.tickets[hash]
	delete(s.previews.tickets, hash)

	return t, ok
}
