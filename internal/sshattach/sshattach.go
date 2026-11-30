// Package sshattach is the SSH gateway (#744, ADR-035): an endpoint the user who
// triggered a job reaches with a key listed on their GitHub account, which lands them in
// that job's VM. It is the only importer of golang.org/x/crypto/ssh.
//
// THE GATEWAY IS AN END, as `billet jobs attach` is. It speaks internal/relay's frames to
// the guest's terminal server, so it is the one part of the control plane's process that
// reads a frame: a data frame's bytes go to the user's channel and nowhere else, and only
// an exit frame decides anything (the session's status, and whether a hold may end).
// Nothing the guest or the client sent is quoted into a log or an error. The plane and the
// node in between still carry the stream unread.
//
// WHO MAY ATTACH IS NOT DECIDED HERE. An Authority answers, for the lease a user names as
// their SSH user name, whose keys may open a terminal; this package proves the client
// holds one of them, and carries the identity it proved only in the Permissions the
// handshake returns for the key the client signed with, never in anything captured beside
// it.
package sshattach

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/junioryono/billet/internal/relay"
)

// ErrRefused is an Authority's answer that this lease may not be attached to by anyone it
// could name. Any other error is could-not-tell; both refuse the connection, and the log
// says which.
var ErrRefused = errors.New("sshattach: refused")

// Admission is who may open a terminal in one lease's VM.
type Admission struct {
	// Login and UserID are the GitHub account the keys are listed on.
	Login  string
	UserID int64
	// Keys are the account's public keys as its page lists them, one authorized_keys
	// line each.
	Keys []string
	// Node and Tier are for the audit line.
	Node string
	Tier string
}

// Authority answers who may attach to a lease, in two steps. Admit says whose keys may,
// and is asked for every key a client offers, before the client proves it holds any, so a
// stranger can make it ask as often as they like: it reads nothing that costs what a
// stranger must not spend. Authorize is asked only once a client has proved it holds one
// of those keys, and may read what Admit must not.
type Authority interface {
	Admit(ctx context.Context, lease string) (Admission, error)
	Authorize(ctx context.Context, lease string, admission Admission) error
}

// Terminals opens the stream to a lease's guest terminal server.
type Terminals interface {
	Open(ctx context.Context, lease string) (io.ReadWriteCloser, error)
}

// Sessions is told when a terminal opens and when it ends, and whether its shell exited,
// which is what may end a hold on a failed job's VM.
type Sessions interface {
	Began(lease string)
	Ended(ctx context.Context, lease string, shellExited bool)
}

// Config is what a gateway is built from.
type Config struct {
	HostKey   HostKey
	Authority Authority
	Terminals Terminals
	Sessions  Sessions
	Log       *slog.Logger

	// MaxSessions bounds authenticated connections across the gateway, and
	// MaxPerLease the terminals open in one VM.
	MaxSessions int
	MaxPerLease int
	// MaxUnauthenticated bounds connections still in their handshake across the gateway,
	// and MaxPerSource those from one address. Past half the first, a new connection is
	// closed at random with a chance that rises to certainty at the bound, as OpenSSH's
	// MaxStartups does, so one address holds at most a few slots and many addresses
	// holding them all still let some users through.
	MaxUnauthenticated int
	MaxPerSource       int
	// HandshakeTimeout bounds a handshake, the Authority's reads included, and the wait
	// for an authenticated connection to ask for its terminal.
	HandshakeTimeout time.Duration
	// Recheck is how often an open terminal's admission is asked again: a user whose
	// access was revoked, or whose key was removed, keeps no terminal past it.
	Recheck time.Duration

	// keyExchange bounds a connection until it names a lease, keyExchangeTimeout but in a
	// test.
	keyExchange time.Duration
	// rekeyThreshold is how many bytes are sent between key exchanges, the library's own
	// default when zero; a test sets it low to stage one.
	rekeyThreshold uint64
	// read is told of every request and channel a connection's readers take, as "global
	// <type>", "channel <type>" or "terminal <type>"; a test orders a client's asking by it.
	read func(what string)
	// joinWait bounds how long a stopping gateway waits for its connections, joinTimeout
	// but in a test.
	joinWait time.Duration
	// closed is told when a terminal's end has closed its channel and not yet its
	// connection; a test acts for the client there.
	closed func()
	// notice is noticeWait but in a test, whose client may answer slower on a loaded
	// machine than a second allows.
	notice time.Duration
}

// Defaults for a Config field left zero.
const (
	DefaultMaxSessions        = 32
	DefaultMaxPerLease        = 4
	DefaultMaxUnauthenticated = 64
	DefaultMaxPerSource       = 4
	DefaultHandshakeTimeout   = 30 * time.Second
	DefaultRecheck            = 5 * time.Minute
	// openTimeout bounds reaching the guest: a node dialling back through the plane.
	openTimeout = 45 * time.Second
	// noticeWait bounds telling a terminal it is no longer admitted: a client that has
	// stopped reading must not keep the terminal open by never taking the line.
	noticeWait = time.Second
	// acceptBackoffMax bounds the pause after a failed accept, as net/http's.
	acceptBackoffMax = time.Second
	// maxAuthTries bounds the keys one connection may offer.
	maxAuthTries = 6
	// keyExchangeTimeout bounds a connection until it first asks to authenticate: the
	// version and key exchanges, which read nothing and need no more. The handshake's own
	// bound, the Authority's reads included, starts at that first ask.
	keyExchangeTimeout = 10 * time.Second
	// acceptFailuresSaid is how many failed accepts in a row are said at Warn before they
	// are said at Error.
	acceptFailuresSaid = 10
	// joinTimeout bounds how long a stopping gateway waits for its connections to end. Each
	// ends within a few seconds of its close, but one x/crypto v0.57.0 has wedged does not:
	// its mux loop writes a channel close's acknowledgement itself, and a client that has
	// started a key exchange and never finishes it leaves that write waiting on the
	// library's condition while the transport's read waits on the mux, which nothing the
	// gateway does can wake. A controller stopping must not wait on it for good.
	joinTimeout = 15 * time.Second
	// refusalsSaid is how many connections turned away at the handshake are said a
	// minute: a stranger can make one a millisecond, and each said would be a journal line.
	// The rest are counted, and the count is said when the minute is over.
	refusalsSaid = 20
)

// The Permissions extensions the handshake carries the proved identity in.
const (
	extLease  = "billet-lease"
	extLogin  = "billet-login"
	extUserID = "billet-user-id"
	extKey    = "billet-key"
	extNode   = "billet-node"
	extTier   = "billet-tier"
)

// Server is a gateway.
type Server struct {
	cfg Config

	mu sync.Mutex
	// handshakes and bySource are the connections still in their handshake, in all and
	// by remote address.
	handshakes int
	bySource   map[string]int
	sessions   int
	perLease   map[string]int
	// refusals holds why a connection's keys were refused, by its remote address, until
	// its handshake ends and the reason is logged once.
	refusals map[string]string
	// refusalMinute began the minute whose refusals refusalsSaidIn and refusalsUnsaid
	// count.
	refusalMinute  time.Time
	refusalsSaidIn int
	refusalsUnsaid int
}

// New builds a gateway.
func New(cfg Config) (*Server, error) {
	if cfg.HostKey.signer == nil || cfg.Authority == nil || cfg.Terminals == nil || cfg.Sessions == nil {
		return nil, errors.New("sshattach: a gateway needs a host key, an authority, terminals and sessions")
	}

	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}

	cfg.MaxSessions = positiveOr(cfg.MaxSessions, DefaultMaxSessions)
	cfg.MaxPerLease = positiveOr(cfg.MaxPerLease, DefaultMaxPerLease)
	cfg.MaxUnauthenticated = positiveOr(cfg.MaxUnauthenticated, DefaultMaxUnauthenticated)
	cfg.MaxPerSource = positiveOr(cfg.MaxPerSource, DefaultMaxPerSource)
	cfg.HandshakeTimeout = positiveOr(cfg.HandshakeTimeout, DefaultHandshakeTimeout)
	cfg.Recheck = positiveOr(cfg.Recheck, DefaultRecheck)
	cfg.keyExchange = positiveOr(cfg.keyExchange, keyExchangeTimeout)
	cfg.joinWait = positiveOr(cfg.joinWait, joinTimeout)
	cfg.notice = positiveOr(cfg.notice, noticeWait)

	if cfg.read == nil {
		cfg.read = func(string) {}
	}

	if cfg.closed == nil {
		cfg.closed = func() {}
	}

	return &Server{cfg: cfg, bySource: map[string]int{}, perLease: map[string]int{}, refusals: map[string]string{}},
		nil
}

// beginHandshake admits a new connection to its handshake, false to close it at once: past
// its address's bound, past the gateway's, or, between half the gateway's bound and all of
// it, at random with a chance that rises to certainty at the bound.
func (s *Server) beginHandshake(source string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	full, start := s.cfg.MaxUnauthenticated, s.cfg.MaxUnauthenticated/2

	switch {
	case s.bySource[source] >= s.cfg.MaxPerSource, s.handshakes >= full:
		return false
	//nolint:gosec // an early drop sheds load at random; no secret rests on which connection it closes
	case s.handshakes >= start && rand.IntN(full-start) < s.handshakes-start:
		return false
	}

	s.handshakes++
	s.bySource[source]++

	return true
}

// heldSessions is how many authenticated connections the gateway holds.
func (s *Server) heldSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.sessions
}

// inHandshake is how many connections are still in their handshake.
func (s *Server) inHandshake() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.handshakes
}

func (s *Server) endHandshake(source string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.handshakes--

	s.bySource[source]--
	if s.bySource[source] <= 0 {
		delete(s.bySource, source)
	}
}

// sourceOf is where a connection comes from, for the per-source bound: its IPv4 address, or
// the /64 an IPv6 address is in, since one host is commonly given a whole /64 and could
// otherwise spread its connections across it.
func sourceOf(conn net.Conn) string {
	addr := conn.RemoteAddr().String()

	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}

	// A LINK-LOCAL PEER'S ZONE is which of the host's interfaces it is on, not part of its
	// address, and kept it would make the address unparsable and the /64 ungrouped.
	host, _, _ = strings.Cut(host, "%")

	ip := net.ParseIP(host)
	if ip == nil || ip.To4() != nil {
		return host
	}

	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// sshConfig is one connection's handshake, whose callbacks read under ctx. The first time
// the client asks to authenticate, its deadline moves from the key exchange's bound to the
// handshake's, which the Authority's reads need.
func (s *Server) sshConfig(ctx context.Context, raw net.Conn) *ssh.ServerConfig {
	var (
		extend    sync.Once
		extendErr error
	)

	c := &ssh.ServerConfig{
		// PUBLIC KEYS ONLY: no password, no keyboard-interactive, and never no
		// authentication at all.
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			// ONLY A NAME WITH A LEASE'S SHAPE IS GIVEN THE HANDSHAKE'S TIME, since only it is
			// asked about: any other is refused at once and keeps the key exchange's bound.
			if IsLease(conn.User()) {
				extend.Do(func() {
					if raw != nil {
						extendErr = raw.SetDeadline(time.Now().Add(s.cfg.HandshakeTimeout))
					}
				})

				// A CONNECTION WHOSE DEADLINE CANNOT BE SET is one nothing bounds.
				if extendErr != nil {
					return nil, errNotAdmitted
				}
			}

			return s.approve(ctx, conn, key)
		},
		VerifiedPublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey, permissions *ssh.Permissions,
			algorithm string,
		) (*ssh.Permissions, error) {
			return s.verified(ctx, conn, key, permissions, algorithm)
		},
		MaxAuthTries:  maxAuthTries,
		ServerVersion: "SSH-2.0-billet",
	}
	c.RekeyThreshold = s.cfg.rekeyThreshold
	c.AddHostKey(s.cfg.HostKey.signer)

	return c
}

func positiveOr[T int | time.Duration](v, fallback T) T {
	if v > 0 {
		return v
	}

	return fallback
}

// IsLease reports whether name has a lease's shape, 32 lowercase hexadecimal digits: what
// a user's SSH user name must be before anything is asked about it.
func IsLease(name string) bool {
	if len(name) != 32 {
		return false
	}

	for _, c := range []byte(name) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// approve answers whether key may be used for the user name a connection gave. It is
// asked for every key a client offers, before the client proves it holds any; what it
// returns is bound to the key by the library and handed back only for the key the client
// then signs with.
func (s *Server) approve(ctx context.Context, conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions,
	error,
) {
	lease := conn.User()
	if !IsLease(lease) {
		s.refused(conn, "the SSH user name is not a lease")

		return nil, errNotAdmitted
	}

	ctx, cancel := context.WithTimeout(ctx, s.cfg.HandshakeTimeout)
	defer cancel()

	admission, err := s.cfg.Authority.Admit(ctx, lease)
	if err != nil {
		if errors.Is(err, ErrRefused) {
			s.refused(conn, err.Error())
		} else {
			s.refused(conn, "could not tell who may attach: "+err.Error())
		}

		return nil, errNotAdmitted
	}

	if !lists(admission.Keys, key.Marshal()) {
		s.refused(conn, "the key offered is not one the job's triggering user lists on GitHub")

		return nil, errNotAdmitted
	}

	return &ssh.Permissions{Extensions: map[string]string{
		extLease: lease, extLogin: admission.Login, extUserID: strconv.FormatInt(admission.UserID, 10),
		extKey: base64.StdEncoding.EncodeToString(key.Marshal()), extNode: admission.Node, extTier: admission.Tier,
	}}, nil
}

// errNotAdmitted is what a client is told, whatever the reason: the reason is the log's.
var errNotAdmitted = errors.New("not admitted")

// lists reports whether any of the authorized_keys lines is the key in wire form.
func lists(lines []string, key []byte) bool {
	for _, line := range lines {
		listed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err == nil && bytes.Equal(listed.Marshal(), key) {
			return true
		}
	}

	return false
}

// verified runs once a client has proved it holds a key approve admitted, and keeps the
// Permissions approve returned for that key. IT CHECKS THEY ARE THAT KEY'S: the library
// binds them to the key that was approved, and this holds the identity to the key that
// was proved even if that binding ever slipped, which is the class CVE-2024-45337 was.
// Then, and only then, it asks the Authority to authorize what that identity may do.
func (s *Server) verified(ctx context.Context, conn ssh.ConnMetadata, key ssh.PublicKey,
	permissions *ssh.Permissions, _ string,
) (*ssh.Permissions, error) {
	if permissions == nil || permissions.Extensions[extKey] != base64.StdEncoding.EncodeToString(key.Marshal()) {
		return nil, errNotAdmitted
	}

	ctx, cancel := context.WithTimeout(ctx, s.cfg.HandshakeTimeout)
	defer cancel()

	if err := s.cfg.Authority.Authorize(ctx, permissions.Extensions[extLease], admissionOf(permissions)); err != nil {
		if errors.Is(err, ErrRefused) {
			s.refused(conn, err.Error())
		} else {
			s.refused(conn, "could not tell whether the user may attach: "+err.Error())
		}

		return nil, errNotAdmitted
	}

	return permissions, nil
}

// admissionOf is the identity a handshake's permissions carry, without its keys.
func admissionOf(p *ssh.Permissions) Admission {
	id, _ := strconv.ParseInt(p.Extensions[extUserID], 10, 64) //nolint:errcheck // approve wrote it from an int64

	return Admission{Login: p.Extensions[extLogin], UserID: id, Node: p.Extensions[extNode],
		Tier: p.Extensions[extTier]}
}

// refused keeps why a connection was refused, the last reason winning, for the one line
// logged when its handshake ends. Keyed by the connection's remote address, which is all
// a failed handshake leaves to find it by.
func (s *Server) refused(conn ssh.ConnMetadata, why string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.refusals[conn.RemoteAddr().String()] = why
}

// sayRefusal logs a connection turned away at its handshake, refusalsSaid a minute, and
// how many more there were once the minute is over.
func (s *Server) sayRefusal(remote, why string) {
	s.mu.Lock()

	now := time.Now()
	unsaid := 0

	if now.Sub(s.refusalMinute) >= time.Minute {
		unsaid = s.refusalsUnsaid
		s.refusalMinute, s.refusalsSaidIn, s.refusalsUnsaid = now, 0, 0
	}

	say := s.refusalsSaidIn < refusalsSaid
	if say {
		s.refusalsSaidIn++
	} else {
		s.refusalsUnsaid++
	}

	s.mu.Unlock()

	if unsaid > 0 {
		s.cfg.Log.Info("more SSH connections to the gateway were not admitted than are said", "unsaid", unsaid,
			"per_minute_said", refusalsSaid)
	}

	if say {
		s.cfg.Log.Info("an SSH connection to the gateway was not admitted", "remote", remote, "reason", why)
	}
}

func (s *Server) takeRefusal(remote string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	why := s.refusals[remote]
	delete(s.refusals, remote)

	return why
}

// Serve accepts connections on ln until ctx ends, then closes ln and every connection
// and returns once each has been joined. A failed accept is retried after a pause, so a
// moment out of descriptors does not stop the gateway.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup

	// CANCEL, CLOSE, THEN JOIN, on every return: an open terminal has no deadline, so
	// joining first would wait on the very connections the cancel closes. The join is
	// bounded, and what it gives up on is said: a connection the SSH library has wedged
	// never ends (joinTimeout).
	defer func() {
		cancel()
		_ = ln.Close()

		joined := make(chan struct{})

		go func() {
			wg.Wait()
			close(joined)
		}()

		bound := time.NewTimer(s.cfg.joinWait)
		defer bound.Stop()

		select {
		case <-joined:
		case <-bound.C:
			s.cfg.Log.Error("the SSH gateway stopped with connections that did not end; they are left to the process's exit",
				"waited", s.cfg.joinWait)
		}
	}()

	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()

	backoff, failures := time.Duration(0), 0

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}

			backoff = min(max(2*backoff, 5*time.Millisecond), acceptBackoffMax)
			failures++

			level := slog.LevelWarn
			if failures > acceptFailuresSaid {
				level = slog.LevelError
			}

			s.cfg.Log.Log(ctx, level, "the SSH gateway could not accept a connection; trying again", "error", err,
				"after", backoff, "failures_in_a_row", failures)

			pause := time.NewTimer(backoff)

			select {
			case <-ctx.Done():
				pause.Stop()

				return nil
			case <-pause.C:
			}

			continue
		}

		backoff, failures = 0, 0

		source := sourceOf(conn)
		if !s.beginHandshake(source) {
			// CLOSED AT ONCE, so the slot goes to somebody who will finish.
			_ = conn.Close()

			continue
		}

		wg.Go(func() { s.serveConn(ctx, conn, source) })
	}
}

// serveConn runs one connection: its handshake under the unauthenticated bound, then its
// one terminal. Every goroutine it starts is joined after the connection is closed, which
// is what ends them.
func (s *Server) serveConn(ctx context.Context, conn net.Conn, source string) {
	var wg sync.WaitGroup
	defer wg.Wait()
	defer conn.Close()

	closeOnStop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer closeOnStop()

	remote := conn.RemoteAddr().String()

	if err := conn.SetDeadline(time.Now().Add(min(s.cfg.keyExchange, s.cfg.HandshakeTimeout))); err != nil {
		s.endHandshake(source)

		return
	}

	sconn, channels, requests, err := ssh.NewServerConn(conn, s.sshConfig(ctx, conn))
	s.endHandshake(source)

	why := s.takeRefusal(remote)

	if err != nil {
		if why != "" {
			s.sayRefusal(remote, why)
		}

		return
	}
	defer sconn.Close()

	// EVERY QUEUE THE LIBRARY FILLS IS READ FROM HERE ON, whatever is decided below, and
	// NO READER WRITES: the library hands each request and channel over by a blocking send
	// into a short buffer, and a send no one reads waits for good, a closed connection
	// notwithstanding. A reader that wrote its refusal itself would wait with it on a client
	// that withholds its window or a key exchange's end, the library's queues would fill
	// behind it down to the transport's own read, and no deadline could then end the
	// connection. Each refusal goes to a writer of its own. Global requests are refused, a
	// port forward among them.
	abandon := func() { _ = conn.Close() }

	refusals := newOwedWriter(&wg, func(r *ssh.Request) { replyTo(r, false) }, abandon)

	wg.Go(func() {
		defer refusals.close()

		for r := range requests {
			s.cfg.read("global " + r.Type)

			if r.WantReply {
				refusals.owe(r)
			}
		}
	})

	rejections := newOwedWriter(&wg, func(r rejection) { reject(r.channel, r.reason, r.message) }, abandon)

	// ONLY WHAT THE HANDSHAKE PROVED: the Permissions the library returns are those of the
	// key the client signed with, whatever other keys it offered first.
	ext := sconn.Permissions.Extensions
	id := identity{lease: ext[extLease], login: ext[extLogin], userID: ext[extUserID], key: ext[extKey],
		node: ext[extNode], tier: ext[extTier], remote: remote, session: newSessionID()}

	if !IsLease(id.lease) || id.login == "" || id.key == "" || id.lease != sconn.User() {
		s.cfg.Log.Error("an SSH connection authenticated without the identity its key was admitted with; closed",
			"remote", remote)
		s.refuseChannels(channels, &wg, rejections, ssh.Prohibited, "this connection is closing")

		return
	}

	if !s.reserve() {
		s.cfg.Log.Info("an SSH connection to the gateway was turned away: the gateway holds as many as it may",
			"lease", id.lease, "login", id.login, "remote", remote)
		s.refuseChannels(channels, &wg, rejections, ssh.ResourceShortage,
			"this gateway holds as many terminals as it may")

		return
	}
	defer s.release()

	s.serveChannels(ctx, conn, id, channels, rejections, &wg)
}

// rejection is a channel a connection is refused, and why.
type rejection struct {
	channel ssh.NewChannel
	reason  ssh.RejectionReason
	message string
}

// owedWriter sends, in order and on a goroutine of its own, what one reader owes a client,
// so the reader never waits on the client. One goroutine at a time owes, and the last
// closes it. A client owed more than maxRepliesOwed is abandoned.
type owedWriter[T any] struct {
	owed      chan T
	abandon   func()
	abandoned bool
}

func newOwedWriter[T any](wg *sync.WaitGroup, send func(T), abandon func()) *owedWriter[T] {
	w := &owedWriter[T]{owed: make(chan T, maxRepliesOwed), abandon: abandon}

	wg.Go(func() {
		for v := range w.owed {
			send(v)
		}
	})

	return w
}

// owe hands v to the writer, abandoning a client that is owed too many.
func (w *owedWriter[T]) owe(v T) {
	select {
	case w.owed <- v:
	default:
		if !w.abandoned {
			w.abandoned = true
			w.abandon()
		}
	}
}

// close says nothing more is owed.
func (w *owedWriter[T]) close() { close(w.owed) }

// refuseChannels takes over the connection's channels, refusing each until they end.
func (s *Server) refuseChannels(channels <-chan ssh.NewChannel, wg *sync.WaitGroup,
	rejections *owedWriter[rejection], reason ssh.RejectionReason, message string,
) {
	wg.Go(func() {
		defer rejections.close()

		for c := range channels {
			s.cfg.read("channel " + c.ChannelType())
			rejections.owe(rejection{channel: c, reason: reason, message: message})
		}
	})
}

// identity is what one authenticated connection proved.
type identity struct {
	lease, login, userID, key, node, tier, remote, session string
}

func newSessionID() string {
	b := make([]byte, 6)
	_, _ = crand.Read(b)

	return hex.EncodeToString(b)
}

func (s *Server) reserve() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.sessions >= s.cfg.MaxSessions {
		return false
	}

	s.sessions++

	return true
}

func (s *Server) release() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.sessions--
}

// takeLease counts a terminal into its VM, false past the bound.
func (s *Server) takeLease(lease string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.perLease[lease] >= s.cfg.MaxPerLease {
		return false
	}

	s.perLease[lease]++

	return true
}

func (s *Server) giveLease(lease string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.perLease[lease]--
	if s.perLease[lease] <= 0 {
		delete(s.perLease, lease)
	}
}

// serveChannels takes the connection's one session channel, which must come before the
// handshake's deadline, and refuses every other.
func (s *Server) serveChannels(ctx context.Context, conn net.Conn, id identity, channels <-chan ssh.NewChannel,
	rejections *owedWriter[rejection], wg *sync.WaitGroup,
) {
	for {
		select {
		case <-ctx.Done():
			s.refuseChannels(channels, wg, rejections, ssh.ConnectionFailed, "this gateway is stopping")

			return
		case newChannel, ok := <-channels:
			if !ok {
				rejections.close()

				return
			}

			s.cfg.read("channel " + newChannel.ChannelType())

			switch {
			case newChannel.ChannelType() != "session":
				rejections.owe(rejection{channel: newChannel, reason: ssh.Prohibited,
					message: "this gateway opens a terminal in a job's VM and nothing else"})
			case !s.takeLease(id.lease):
				rejections.owe(rejection{channel: newChannel, reason: ssh.ResourceShortage,
					message: "this job's VM has as many terminals open as it may"})
			default:
				// REFUSED FROM HERE ON, while the terminal runs: one a connection.
				s.refuseChannels(channels, wg, rejections, ssh.ResourceShortage, "one terminal a connection")

				s.serveSession(ctx, conn, id, newChannel, wg)
				s.giveLease(id.lease)

				return
			}
		}
	}
}

// window is a terminal's size, rows then columns.
type window struct{ rows, cols uint16 }

// serveSession runs the connection's terminal: it waits for the client's pty and shell
// requests, opens the guest, and bridges the two until either ends.
func (s *Server) serveSession(ctx context.Context, conn net.Conn, id identity, newChannel ssh.NewChannel,
	wg *sync.WaitGroup,
) {
	// A FAILED ACCEPT IS THE LIBRARY'S TO DRAIN AND IT CANNOT: x/crypto v0.57.0 marks the
	// channel established before it writes the confirmation and returns no requests when
	// the write fails, so requests a client pipelined to it then have no reader. Only a
	// client that has stopped reading its own connection can make that write fail.
	channel, requests, err := newChannel.Accept()
	if err != nil {
		return
	}
	defer channel.Close()

	terminal := newTerminalRequests(func() { _ = conn.Close() })
	terminal.read = s.cfg.read
	defer terminal.finish()

	// ONE READER OWNS THE CHANNEL'S REQUESTS FROM HERE UNTIL THEY END, whichever way this
	// returns: the library hands each one over by a blocking send into a short buffer, so a
	// client that keeps resizing its window while its VM is reached, or after it could not
	// be, would otherwise stop the connection's every goroutine for good. One writer sends
	// what it owes.
	wg.Go(func() { terminal.serve(requests) })
	wg.Go(terminal.write)

	// THE HANDSHAKE'S DEADLINE STILL HOLDS the connection, so a client that asks for nothing
	// is closed by it.
	select {
	case <-ctx.Done():
		return
	case <-terminal.ended:
		return
	case <-terminal.shell:
	}

	size := terminal.size()

	// THE OPENING HAS A DEADLINE OF ITS OWN: reaching the guest's bound, and then noticeWait
	// for the shell's answer and any notice, so a client that withholds its window or stops
	// reading must not hold the connection while nothing yet watches it. The terminal clears
	// it once the bridge, which ends on its own, owns the connection.
	if err := conn.SetDeadline(time.Now().Add(openTimeout + s.cfg.notice)); err != nil {
		return
	}

	// COUNTED BEFORE THE GUEST IS REACHED, so a hold cannot end between the guest opening
	// and the count, which would destroy the VM under a terminal just opened; a guest that
	// is not reached is counted out again, ending nothing.
	s.cfg.Sessions.Began(id.lease)

	openCtx, cancel := context.WithTimeout(ctx, openTimeout)
	guest, err := s.cfg.Terminals.Open(openCtx, id.lease)

	cancel()

	// NOTHING AFTER THIS MAY WAIT ON THE CLIENT LONGER than a notice does.
	if derr := conn.SetDeadline(time.Now().Add(s.cfg.notice)); derr != nil && err == nil {
		_ = guest.Close()
		s.cfg.Sessions.Ended(ctx, id.lease, false)

		return
	}

	if err != nil {
		s.cfg.Sessions.Ended(ctx, id.lease, false)
		terminal.answer(false)
		s.cfg.Log.Warn("could not reach a job's VM for an SSH terminal", "lease", id.lease, "login", id.login,
			"session", id.session, "error", err)
		tell(channel, "billet: this job's VM could not be reached; it may have ended\r\n")

		return
	}

	terminal.answer(true)

	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = guest.Close()
		s.cfg.Sessions.Ended(ctx, id.lease, false)

		return
	}

	began := time.Now()
	s.cfg.Log.Info("a GitHub user opened a terminal in a job's VM over SSH", "lease", id.lease, "node", id.node,
		"tier", id.tier, "login", id.login, "github_user_id", id.userID, "key", keyFingerprint(id.key),
		"remote", id.remote, "session", id.session)

	exited := s.bridge(ctx, id, conn, channel, terminal, guest, size, wg)

	s.cfg.Log.Info("a GitHub user's terminal in a job's VM ended", "lease", id.lease, "login", id.login,
		"session", id.session, "duration", time.Since(began).Round(time.Second), "shell_exited", exited)

	// THE SERVER'S OWN CONTEXT: Sessions tells a controller stopping from a shell that
	// exited, and bounds its own write.
	s.cfg.Sessions.Ended(ctx, id.lease, exited)
}

// terminalRequests reads a session channel's requests for as long as it has any: a pty's
// and a window's size, the one shell, and a refusal for everything else, exec, a
// subsystem (sftp), an environment, X11, an agent and a second shell among them.
//
// THE READER NEVER WRITES. Every reply it owes goes, in the order asked, to one writer of
// its own: a reply can wait on the client (a window it withholds, a key exchange it never
// finishes), and a reader waiting with it would stop the library's every queue behind it,
// down to the transport's read, which is then no longer reading and so is woken by no
// deadline. A client owing more than maxRepliesOwed replies is abandoned.
//
// A REFUSAL NEVER OVERTAKES THE SHELL'S ANSWER: a channel's replies name no request, so a
// client reads them in the order it asked, and the writer waits for the shell's answer
// before anything asked after it.
type terminalRequests struct {
	mu     sync.Mutex
	window window

	// shell is the shell request, once; resized the newest window after it; ended is
	// closed when the channel has no more requests.
	shell   chan *ssh.Request
	resized chan window
	ended   chan struct{}

	// owed is the replies the reader owes, in order; shellOK is the shell's answer and
	// shellSent closed once it is sent; written is closed when the writer has returned, and
	// stopped when the terminal has.
	owed      chan owedReply
	shellOK   chan bool
	shellSent chan struct{}
	written   chan struct{}
	stopped   chan struct{}
	abandoned bool

	// reply answers a request, replyTo but in a test; abandon ends the connection; read is
	// told of each request taken.
	reply   func(*ssh.Request, bool)
	abandon func()
	read    func(string)
}

// owedReply is one reply the reader owes: ok for req, or, for the shell, its answer.
type owedReply struct {
	req   *ssh.Request
	ok    bool
	shell bool
}

// maxRepliesOwed is how many replies a client may be owed at once. A client that stops
// taking what it is sent and goes on asking is not answering, and is abandoned rather
// than remembered.
const maxRepliesOwed = 64

func newTerminalRequests(abandon func()) *terminalRequests {
	return &terminalRequests{shell: make(chan *ssh.Request, 1), resized: make(chan window, 1),
		ended: make(chan struct{}), owed: make(chan owedReply, maxRepliesOwed), shellOK: make(chan bool, 1),
		shellSent: make(chan struct{}), written: make(chan struct{}), stopped: make(chan struct{}),
		reply: replyTo, abandon: abandon, read: func(string) {}}
}

// answer answers the shell, and returns once the answer is sent or the writer has gone:
// what the terminal writes next must follow it.
func (t *terminalRequests) answer(ok bool) {
	t.shellOK <- ok

	select {
	case <-t.shellSent:
	case <-t.written:
	}
}

// finish says the terminal has ended, so the writer waits for no shell's answer.
func (t *terminalRequests) finish() { close(t.stopped) }

// size is the window the client asked for before its shell.
func (t *terminalRequests) size() window {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.window
}

// serve reads requests until they end, never waiting on whoever takes what it hands on.
func (t *terminalRequests) serve(requests <-chan *ssh.Request) {
	defer close(t.ended)
	defer close(t.owed)

	shelled := false

	for req := range requests {
		t.read("terminal " + req.Type)

		switch {
		case req.Type == "pty-req" && !shelled:
			w, parsed := parsePty(req.Payload)
			if parsed {
				t.setWindow(w)
			}

			t.owe(owedReply{req: req, ok: parsed})
		case req.Type == "window-change":
			w, parsed := parseWindow(req.Payload)

			switch {
			case !parsed:
			case shelled:
				t.resize(w)
			default:
				t.setWindow(w)
			}
		case req.Type == "shell" && !shelled:
			shelled = true
			t.owe(owedReply{req: req, shell: true})
			t.shell <- req
		default:
			t.owe(owedReply{req: req})
		}
	}
}

// owe hands a reply to the writer, abandoning a client that is owed too many.
func (t *terminalRequests) owe(r owedReply) {
	if !r.req.WantReply && !r.shell {
		return
	}

	select {
	case t.owed <- r:
	default:
		if !t.abandoned {
			t.abandoned = true
			t.abandon()
		}
	}
}

// write sends the replies owed, in order, until there are no more.
func (t *terminalRequests) write() {
	defer close(t.written)

	for r := range t.owed {
		if !r.shell {
			t.reply(r.req, r.ok)

			continue
		}

		select {
		case ok := <-t.shellOK:
			t.reply(r.req, ok)
			close(t.shellSent)
		case <-t.stopped:
			return
		}
	}
}

func (t *terminalRequests) setWindow(w window) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.window = w
}

// resize hands on the newest window, replacing one not yet taken. serve is its only
// sender, so the second send always finds room.
func (t *terminalRequests) resize(w window) {
	select {
	case <-t.resized:
	default:
	}

	t.resized <- w
}

// deadlineCloser is the connection as a terminal's end uses it.
type deadlineCloser interface {
	SetDeadline(t time.Time) error
	Close() error
}

// endTerminal ends a terminal: its guest, then its channel, then its connection, giving the
// connection notice to finish what it has, reads and writes alike, and the client notice
// to close its end of the channel, which ends closes.
//
// THE WHOLE DEADLINE, NOT ONLY THE WRITES': a write held back while a key exchange the
// client never finishes is waiting on the library's condition, which no write deadline
// wakes; the read that then fails does. THE CLIENT'S CLOSE, AWAITED A MOMENT: during a key
// exchange the status and the close are only queued, and a connection closed at once would
// take them with it, so a responsive client would hear its shell end without its status.
// closed is told once the channel is closed and the connection not yet.
func endTerminal(guest, channel io.Closer, conn deadlineCloser, ended <-chan struct{}, notice time.Duration,
	closed func(),
) {
	_ = guest.Close()
	//nolint:errcheck // the connection is closed below whatever this answers; it only bounds the wait before
	conn.SetDeadline(time.Now().Add(notice))
	_ = channel.Close()

	closed()

	grace := time.NewTimer(notice)

	select {
	case <-ended:
	case <-grace.C:
	}

	grace.Stop()

	_ = conn.Close()
}

func replyTo(req *ssh.Request, ok bool) {
	if req != nil && req.WantReply {
		//nolint:errcheck // a reply that cannot be sent is a connection going, which its channel's end says next.
		req.Reply(ok, nil)
	}
}

// reject refuses a channel the client asked for.
func reject(c ssh.NewChannel, reason ssh.RejectionReason, message string) {
	//nolint:errcheck // a refusal that cannot be sent is a connection going, which the loop sees next.
	c.Reject(reason, message)
}

// tell writes billet's own line to a terminal's stderr.
func tell(channel ssh.Channel, line string) {
	//nolint:errcheck // what billet says to a terminal that is ending is best effort; the end is the answer.
	io.WriteString(channel.Stderr(), line)
}

func keyFingerprint(encoded string) string {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return ""
	}

	key, err := ssh.ParsePublicKey(raw)
	if err != nil {
		return ""
	}

	return ssh.FingerprintSHA256(key)
}

// bridge joins a client's channel to the guest's frames until either ends, the context
// does or the admission no longer holds, and reports whether the guest said its shell
// exited. It closes the guest, the channel and THE CONNECTION before it returns: closing a
// channel only sends a message, a writer waiting on a client that withholds its window
// wakes only when the connection goes, and one waiting on a client that stopped reading
// its socket holds the transport's lock a channel's close needs. So the connection is given
// noticeWait to finish, the channel is closed (which a responsive client
// is told, after its shell's status), and then the connection. The goroutines it starts
// end with the connection.
func (s *Server) bridge(ctx context.Context, id identity, conn net.Conn, channel ssh.Channel,
	terminal *terminalRequests, guest io.ReadWriteCloser, size window, wg *sync.WaitGroup,
) bool {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var closeOnce sync.Once

	closeBoth := func() {
		closeOnce.Do(func() { endTerminal(guest, channel, conn, terminal.ended, s.cfg.notice, s.cfg.closed) })
	}
	defer closeBoth()

	stop := context.AfterFunc(ctx, closeBoth)
	defer stop()

	var writing sync.Mutex

	write := func(kind byte, payload []byte) error {
		writing.Lock()
		defer writing.Unlock()

		return relay.WriteFrame(guest, kind, payload)
	}

	if size.rows > 0 && size.cols > 0 && write(relay.KindResize, relay.ResizePayload(size.rows, size.cols)) != nil {
		return false
	}

	// THE CLIENT'S KEYS, as data frames. Its end of input says nothing of the shell.
	wg.Go(func() {
		buf := make([]byte, 16<<10)

		for {
			n, err := channel.Read(buf)
			if n > 0 && write(relay.KindData, buf[:n]) != nil {
				cancel()

				return
			}

			if err != nil {
				return
			}
		}
	})

	// THE CLIENT'S WINDOW, as resize frames: the newest size, since one a client sent while
	// another was being written is already out of date. Its requests' end is the channel's.
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-terminal.ended:
				cancel()

				return
			case w := <-terminal.resized:
				if write(relay.KindResize, relay.ResizePayload(w.rows, w.cols)) != nil {
					cancel()

					return
				}
			}
		}
	})

	// THE ADMISSION, AGAIN, on its own clock: revoked access, a removed key or an answer
	// that cannot tell ends the terminal.
	wg.Go(func() {
		ticker := time.NewTicker(s.cfg.Recheck)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if why := s.stillAdmitted(ctx, id); why != "" {
					s.cfg.Log.Info("ended an SSH terminal whose admission no longer holds", "lease", id.lease,
						"login", id.login, "session", id.session, "reason", why)

					// THE NOTICE IS BOUNDED AND THE END IS NOT: a client that stopped taking
					// its window would hold a blocking write, and the terminal with it.
					told := make(chan struct{})

					wg.Go(func() {
						defer close(told)

						tell(channel, "\r\nbillet: this terminal is no longer admitted\r\n")
					})

					notice := time.NewTimer(s.cfg.notice)

					select {
					case <-told:
					case <-notice.C:
					}

					notice.Stop()

					cancel()

					return
				}
			}
		}
	})

	// THE GUEST'S FRAMES: data to the client unread, and an exit frame its status.
	for {
		frame, err := relay.ReadFrame(guest)
		if err != nil {
			return false
		}

		switch frame.Kind {
		case relay.KindData:
			if _, err := channel.Write(frame.Payload); err != nil {
				return false
			}
		case relay.KindExit:
			status, err := relay.ParseExit(frame.Payload)
			if err != nil {
				return false
			}

			// THE STATUS HAS A NOTICE'S TIME, reads and writes alike, like every write that ends
			// a terminal: a client that withholds its window or a key exchange's end would
			// otherwise keep a shell that has exited, and its hold, open.
			//nolint:errcheck // the terminal ends next whatever this answers; it only bounds the status's send
			conn.SetDeadline(time.Now().Add(s.cfg.notice))
			//nolint:errcheck // a client that has gone hears no status; the shell's exit is the guest's word all the same.
			channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(status)}))

			return true
		}
	}
}

// stillAdmitted asks the Authority again and says why a terminal may no longer stay open,
// empty while it may.
func (s *Server) stillAdmitted(ctx context.Context, id identity) string {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.HandshakeTimeout)
	defer cancel()

	admission, err := s.cfg.Authority.Admit(ctx, id.lease)
	if err != nil {
		return err.Error()
	}

	if admission.Login != id.login || strconv.FormatInt(admission.UserID, 10) != id.userID {
		return "the job's triggering user is somebody else now"
	}

	raw, err := base64.StdEncoding.DecodeString(id.key)
	if err != nil || !lists(admission.Keys, raw) {
		return "the key this terminal was opened with is no longer listed on the user's GitHub account"
	}

	if err := s.cfg.Authority.Authorize(ctx, id.lease, admission); err != nil {
		return err.Error()
	}

	return ""
}

// parsePty reads a pty-req's window: TERM, then columns, rows, pixels and modes.
func parsePty(payload []byte) (window, bool) {
	var req struct {
		Term    string
		Columns uint32
		Rows    uint32
		Width   uint32
		Height  uint32
		Modes   string
	}
	if ssh.Unmarshal(payload, &req) != nil {
		return window{}, false
	}

	return clampWindow(req.Rows, req.Columns), true
}

// parseWindow reads a window-change's: columns, rows, and pixels.
func parseWindow(payload []byte) (window, bool) {
	var req struct {
		Columns uint32
		Rows    uint32
		Width   uint32
		Height  uint32
	}
	if ssh.Unmarshal(payload, &req) != nil {
		return window{}, false
	}

	return clampWindow(req.Rows, req.Columns), true
}

func clampWindow(rows, cols uint32) window {
	return window{rows: uint16(min(rows, 0xffff)), cols: uint16(min(cols, 0xffff))}
}
