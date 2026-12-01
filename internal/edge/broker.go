package edge

import (
	"net/http"
	"net/url"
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
	// mint tickets in the person's name without the person seeing the provider.
	if !topLevelNavigation(r) || r.Method != http.MethodGet {
		http.Error(w, "an application's sign-in is started by a navigation", http.StatusForbidden)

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

		http.Error(w, "the preview's session has ended; open it again", http.StatusUnauthorized)

		return
	}

	// THE COMPUTE THE TICKET IS BOUND TO is the one the preview is bound to now, the
	// owner authorised again for it.
	b, status := s.bindPreview(r.Context(), ps, grant, port, workspace)
	if b == nil {
		http.Error(w, previewRefusal(status), status)

		return
	}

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
	case len(q["response_mode"]) > 1 || (q.Get("response_mode") != "" && q.Get("response_mode") != "query"):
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

	if s.opts.Previews != nil && s.underPreviewDomain(host) {
		return true
	}

	origin, err := url.Parse(s.opts.Origin)

	return err != nil || (strings.EqualFold(strings.TrimSuffix(origin.Hostname(), "."), host) &&
		portOf(origin) == portOf(u))
}

// portOf is u's port, its scheme's own when it names none.
func portOf(u *url.URL) string {
	switch {
	case u.Port() != "":
		return u.Port()
	case strings.EqualFold(u.Scheme, "http"):
		return "80"
	default:
		return "443"
	}
}

// brokerCallbackPath says p is a path on a preview the provider's answer may be forwarded
// to: absolute, one slash, no query or fragment, nothing the edge reads as a path of its
// own, and short.
func brokerCallbackPath(p string) bool {
	return len(p) <= 1024 && strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") &&
		!strings.ContainsAny(p, "?#\\") && !strings.HasPrefix(p, "/__billet/") && p != "/__billet" &&
		!strings.ContainsFunc(p, func(r rune) bool { return r < 0x21 || r == 0x7f })
}

// brokerCallback is the provider's answer, on the control plane's origin: forwarded to the
// application's callback once the ticket it carries is used, by the session it was minted
// for, while the workspace still runs on the compute it named. A refusal forwards nothing
// and quotes nothing the provider sent.
func (s *Server) brokerCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")

	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["state"]) != 1 {
		http.Error(w, "that is not an answer to an application's sign-in", http.StatusBadRequest)

		return
	}

	// THE TICKET IS SPENT BEFORE IT IS JUDGED, so a refusal leaves none to try again.
	t, ok := s.takeTicket(webauth.Secret(q.Get("state")).Hash())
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
	if refused != nil {
		http.Error(w, "the session that started this sign-in has ended", http.StatusUnauthorized)

		return
	}

	target, status := s.authorizePreview(r.Context(), grant, t.port, t.workspace)
	switch {
	case status != http.StatusOK:
		http.Error(w, previewRefusal(status), status)

		return
	case target.Compute != t.compute:
		http.Error(w, "the workspace moved while its application signed in; start it again", http.StatusConflict)

		return
	}

	forward := url.Values{}
	for k, vs := range q {
		if k != "state" {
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

	http.Redirect(w, r, to, http.StatusSeeOther)
}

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
