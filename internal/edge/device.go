package edge

import (
	"crypto/rand"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/webauth"
)

// The device authorization grant (RFC 8628), for billet's command line alone:
// on a host with no browser, in an SSH session or inside a workspace, a person
// approves the command in a browser anywhere, by a short code the command shows.
//
// A CODE IS APPROVED ONLY BY AN EXPLICIT CONFIRMATION that names what asked: the
// client, the address its request came from as this edge saw it, and when. A
// device code is phishing's favourite shape (somebody else's command, a code
// pasted into a person's browser), so the page says to approve only a code the
// person started themselves, just now, and nothing is approved by visiting a link.

// The device grant's bounds.
const (
	deviceLife     = 10 * time.Minute
	deviceInterval = 5 * time.Second
	maxDevices     = 1024
	// maxDevicesPerAddress bounds what one address holds of the table, so one
	// client cannot take every slot; many addresses can, which delays device
	// sign-in and never loopback sign-in (the new ADR says so).
	maxDevicesPerAddress = 8
	// userCodeGuesses is how many unknown codes one session may try in
	// userCodeWindow before its lookups are refused for the rest of it.
	userCodeGuesses = 5
	userCodeWindow  = time.Minute
)

// userCodeAlphabet has no vowel, so no code spells a word, and no character a
// person confuses with another.
const userCodeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"

// deviceState is where a device request is.
type deviceState int

const (
	devicePending deviceState = iota
	deviceApproved
	deviceDenied
)

// deviceRequest is one device authorization waiting for its person.
type deviceRequest struct {
	id         string
	userCode   string
	resource   string
	address    string
	askedAt    time.Time
	expires    time.Time
	interval   time.Duration
	lastPoll   time.Time
	state      deviceState
	person     webauth.Principal
	approvedAt time.Time
	codeHashed string
}

// deviceBook is the device requests waiting, by the hash of their device code.
type deviceBook struct {
	mu       sync.Mutex
	byDevice map[string]*deviceRequest
	byUser   map[string]*deviceRequest
	guesses  map[string][]time.Time
}

// prune drops what has expired. The caller holds mu.
func (b *deviceBook) prune(now time.Time) {
	for h, d := range b.byDevice {
		if !now.Before(d.expires) {
			delete(b.byDevice, h)
			delete(b.byUser, d.userCode)
		}
	}
}

// requestAddress is the address a request came from as this edge saw it: a
// proxy's, when one is in front, since no forwarded header is trusted.
func requestAddress(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}

	return host
}

// newUserCode draws XXXX-XXXX from the alphabet.
func newUserCode() (string, error) {
	var b strings.Builder

	for i := range 8 {
		if i == 4 {
			b.WriteByte('-')
		}

		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(userCodeAlphabet))))
		if err != nil {
			return "", err
		}
		b.WriteByte(userCodeAlphabet[n.Int64()])
	}

	return b.String(), nil
}

// normalUserCode is a code as a person typed it, upper-cased and with its
// separators put back where the code has them.
func normalUserCode(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r == '-' || r == ' ':
			return -1
		}

		return r
	}, s)
	if len(s) != 8 {
		return ""
	}

	return s[:4] + "-" + s[4:]
}

// deviceAuthorization begins a device grant for billet's command line.
func (s *Server) deviceAuthorization(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "the request is not a form")

		return
	}

	f := r.PostForm
	if f.Get("client_id") != cliClientID {
		writeOAuthError(w, http.StatusBadRequest, "unauthorized_client",
			"the device grant is billet's command line's alone")

		return
	}

	if sc := f.Get("scope"); sc != "" && sc != webauth.ScopeWorkspaces {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "the one scope is workspaces")

		return
	}

	resource := f.Get("resource")
	if resource == "" {
		resource = s.resource(resourceAPI)
	}
	if !s.knownResource(resource) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "the resource is not one of this control plane's")

		return
	}

	device, err1 := webauth.NewToken(webauth.DeviceCodePrefix)
	id, err2 := webauth.NewSessionID()
	if err1 != nil || err2 != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "a code could not be drawn")

		return
	}

	now := s.opts.Now()
	address := requestAddress(r)

	b := &s.devices
	b.mu.Lock()

	if b.byDevice == nil {
		b.byDevice, b.byUser, b.guesses = map[string]*deviceRequest{}, map[string]*deviceRequest{},
			map[string][]time.Time{}
	}
	b.prune(now)

	held := 0
	for _, d := range b.byDevice {
		if d.address == address {
			held++
		}
	}

	if len(b.byDevice) >= maxDevices || held >= maxDevicesPerAddress {
		b.mu.Unlock()
		writeOAuthError(w, http.StatusServiceUnavailable, "slow_down",
			"too many device sign-ins are waiting; try again in a few minutes, or sign in in a browser on this machine")

		return
	}

	var user string
	for range 8 {
		code, err := newUserCode()
		if err == nil && b.byUser[code] == nil {
			user = code

			break
		}
	}
	if user == "" {
		b.mu.Unlock()
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "a code could not be drawn")

		return
	}

	d := &deviceRequest{id: id, userCode: user, resource: resource, address: address, askedAt: now,
		expires: now.Add(deviceLife), interval: deviceInterval, codeHashed: device.Hash()}
	b.byDevice[d.codeHashed] = d
	b.byUser[user] = d
	b.mu.Unlock()

	verify := s.opts.Origin + "/oauth/device"
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"device_code": device.Reveal(), "user_code": user, "verification_uri": verify,
		"verification_uri_complete": verify + "?user_code=" + url.QueryEscape(user),
		"expires_in":                int(deviceLife.Seconds()), "interval": int(deviceInterval.Seconds()),
	})
}

// exchangeDevice answers a device grant's poll: pending, too fast, denied,
// expired, or the tokens once its person approved it.
func (s *Server) exchangeDevice(w http.ResponseWriter, r *http.Request, f url.Values) {
	if f.Get("client_id") != cliClientID {
		writeOAuthError(w, http.StatusBadRequest, "unauthorized_client", "the device grant is billet's command line's alone")

		return
	}

	now := s.opts.Now()
	hash := webauth.HashOf(f.Get("device_code"))

	b := &s.devices
	b.mu.Lock()

	d, ok := b.byDevice[hash]
	if !ok || !now.Before(d.expires) {
		if ok {
			delete(b.byDevice, hash)
			delete(b.byUser, d.userCode)
		}
		b.mu.Unlock()
		writeOAuthError(w, http.StatusBadRequest, "expired_token", "the device code is unknown or has expired")

		return
	}

	switch d.state {
	case deviceDenied:
		delete(b.byDevice, hash)
		delete(b.byUser, d.userCode)
		b.mu.Unlock()
		writeOAuthError(w, http.StatusBadRequest, "access_denied", "the person declined")

		return
	case devicePending:
		tooFast := !d.lastPoll.IsZero() && now.Sub(d.lastPoll) < d.interval
		d.lastPoll = now
		if tooFast {
			d.interval += 5 * time.Second
			b.mu.Unlock()
			writeOAuthError(w, http.StatusBadRequest, "slow_down", "polled faster than the interval")

			return
		}
		b.mu.Unlock()
		writeOAuthError(w, http.StatusBadRequest, "authorization_pending", "the person has not answered yet")

		return
	case deviceApproved:
	}

	// SPENT BY THE POLL THAT TAKES IT, whatever the write then does: a device code
	// is exchanged once.
	delete(b.byDevice, hash)
	delete(b.byUser, d.userCode)
	b.mu.Unlock()

	c, _ := s.clientNamed(cliClientID)
	s.mint(w, r, d.person, d.approvedAt, c, grantDevice, "", d.resource, webauth.ScopeWorkspaces)
}

// deviceGet is the page a person enters a code on.
func (s *Server) deviceGet(w http.ResponseWriter, r *http.Request) {
	g, _, ok := s.consentPerson(w, r)
	if !ok {
		return
	}

	expires := s.opts.Now().Add(signInLife)
	s.page(w, http.StatusOK, "", deviceEntryPage{Person: personName(g.Principal),
		UserCode:  normalUserCode(r.URL.Query().Get("user_code")),
		FormToken: s.formToken("device-lookup", g.Principal.SessionID, "", expires)})
}

// devicePost is a person looking a code up, then approving or denying it: two
// posts, each from this origin with a form token bound to the session, and the
// second to the one request the first showed.
func (s *Server) devicePost(w http.ResponseWriter, r *http.Request) {
	if !webauth.OriginIs(r, s.opts.Origin) {
		s.page(w, http.StatusForbidden, "", errorPage{Title: "This request cannot be completed",
			Words: webauth.ErrWrongOrigin.Error()})

		return
	}

	if err := r.ParseForm(); err != nil {
		s.page(w, http.StatusBadRequest, "", errorPage{Title: "This request cannot be completed",
			Words: "the form could not be read"})

		return
	}

	g, proved, ok := s.consentPerson(w, r)
	if !ok {
		return
	}

	session := g.Principal.SessionID
	f := r.PostForm
	now := s.opts.Now()

	if f.Get("step") == "lookup" {
		s.deviceLookup(w, g, f, now)

		return
	}

	b := &s.devices
	b.mu.Lock()
	defer b.mu.Unlock()

	d := b.byUser[normalUserCode(f.Get("user_code"))]
	if d == nil || !now.Before(d.expires) || d.state != devicePending ||
		!s.checkFormToken(f.Get("form_token"), "device-confirm", session, d.id) {
		s.page(w, http.StatusForbidden, "", errorPage{Title: "This code cannot be approved",
			Words: "it has expired, was answered already, or this page was shown for another sign-in; " +
				"run the command again"})

		return
	}

	if !oneDecision(f) {
		s.page(w, http.StatusBadRequest, "", errorPage{Title: "This answer cannot be read",
			Words: "it is neither one approval nor one denial; run the command again"})

		return
	}
	if f.Get("decision") != "approve" {
		d.state = deviceDenied
		s.page(w, http.StatusOK, "", donePage{Title: "Declined", Words: "The command was not signed in."})

		return
	}

	d.state, d.person, d.approvedAt = deviceApproved, g.Principal, proved
	s.opts.Log.Info("a person approved a device sign-in", "subject", g.Principal.Subject, "address", d.address)
	s.page(w, http.StatusOK, "", donePage{Title: "Approved",
		Words: "Your approval is recorded; the command finishes signing in, and your terminal says how it ended. " +
			"You can close this page."})
}

// deviceLookup finds the request a typed code names and shows what asked, for
// the person to approve or deny. Unknown codes are counted per session.
func (s *Server) deviceLookup(w http.ResponseWriter, g *webauth.Grant, f url.Values, now time.Time) {
	session := g.Principal.SessionID

	if !s.checkFormToken(f.Get("form_token"), "device-lookup", session, "") {
		s.page(w, http.StatusForbidden, "", errorPage{Title: "This page has expired",
			Words: "open the address the command printed again"})

		return
	}

	b := &s.devices
	b.mu.Lock()

	if b.guesses == nil {
		b.guesses = map[string][]time.Time{}
	}

	// EVERY SESSION'S STALE GUESSES ARE FORGOTTEN, so sessions that came and went
	// leave nothing behind.
	for other, at := range b.guesses {
		if len(at) == 0 || now.Sub(at[len(at)-1]) >= userCodeWindow {
			delete(b.guesses, other)
		}
	}

	recent := b.guesses[session][:0]
	for _, at := range b.guesses[session] {
		if now.Sub(at) < userCodeWindow {
			recent = append(recent, at)
		}
	}
	b.guesses[session] = recent
	if len(recent) == 0 {
		delete(b.guesses, session)
	}

	if len(recent) >= userCodeGuesses {
		b.mu.Unlock()
		s.page(w, http.StatusTooManyRequests, "", errorPage{Title: "Too many codes",
			Words: "too many codes that name nothing were tried; wait a minute"})

		return
	}

	d := b.byUser[normalUserCode(f.Get("user_code"))]
	if d == nil || !now.Before(d.expires) || d.state != devicePending {
		b.guesses[session] = append(b.guesses[session], now)
		b.mu.Unlock()
		s.page(w, http.StatusNotFound, "", errorPage{Title: "No such code",
			Words: "no sign-in waits on that code; check it, or run the command again"})

		return
	}

	page := deviceConfirmPage{Person: personName(g.Principal), UserCode: d.userCode, Address: d.address,
		AskedAt: d.askedAt.UTC().Format(time.RFC1123), Resource: d.resource,
		FormToken: s.formToken("device-confirm", session, d.id, d.expires)}
	b.mu.Unlock()

	s.page(w, http.StatusOK, "", page)
}
