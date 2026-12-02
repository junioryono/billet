package sshattach

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/junioryono/billet/internal/relay"
)

const testLease = "0123456789abcdef0123456789abcdef"

// newKey is a client key and the authorized_keys line its account would list.
func newKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()

	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}

	return signer, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
}

// fakeAuthority answers one admission, or an error, and counts what it was asked.
type fakeAuthority struct {
	mu        sync.Mutex
	admission Admission
	err       error
	asked     int
	// authorizeErr is Authorize's answer, and authorized what it was asked about.
	authorizeErr error
	authorized   []Admission
}

func (a *fakeAuthority) Authorize(_ context.Context, lease string, admission Admission) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if lease != testLease {
		return fmt.Errorf("%w: no such lease", ErrRefused)
	}

	a.authorized = append(a.authorized, admission)

	return a.authorizeErr
}

func (a *fakeAuthority) authorizations() []Admission {
	a.mu.Lock()
	defer a.mu.Unlock()

	return slices.Clone(a.authorized)
}

func (a *fakeAuthority) setAuthorize(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.authorizeErr = err
}

func (a *fakeAuthority) Admit(_ context.Context, lease string) (Admission, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.asked++

	if lease != testLease {
		return Admission{}, fmt.Errorf("%w: no such lease", ErrRefused)
	}

	return a.admission, a.err
}

func (a *fakeAuthority) set(admission Admission, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.admission, a.err = admission, err
}

func (a *fakeAuthority) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.asked
}

// fakeGuest is a terminal server on the far end of a pipe: it echoes data, records each
// window, and answers a line "exit N" with an exit frame of status N. With flood set it
// writes output without end from its first window on, as a busy shell would. Each serve
// that returns is sent on ended.
type fakeGuest struct {
	mu      sync.Mutex
	windows [][2]uint16
	flood   bool
	// chunk is how many bytes each of the flood's writes carries, 32 KiB when zero; start,
	// when set, is what the flood waits for.
	chunk int
	start chan struct{}
	ended chan struct{}
	// speak and exitNow, when set, are what a line "later N" waits for: speak before the
	// guest writes 300 bytes and then one more, exitNow before it exits with status N.
	speak   chan struct{}
	exitNow chan struct{}
	// flooded is how many bytes the flood has written.
	flooded atomic.Int64
}

func (g *fakeGuest) serve(conn net.Conn) {
	defer func() {
		if g.ended != nil {
			g.ended <- struct{}{}
		}
	}()

	// THE FLOOD ENDS WITH THE STREAM and is joined before the stream is said to have ended:
	// its start, if it has one, is given up when the stream goes.
	var flood sync.WaitGroup

	stopped := make(chan struct{})

	defer flood.Wait()
	defer close(stopped)
	defer conn.Close()

	flooding := false

	var line bytes.Buffer

	for {
		frame, err := relay.ReadFrame(conn)
		if err != nil {
			return
		}

		switch frame.Kind {
		case relay.KindResize:
			rows, cols, err := relay.ParseResize(frame.Payload)
			if err != nil {
				return
			}

			g.mu.Lock()
			g.windows = append(g.windows, [2]uint16{rows, cols})
			g.mu.Unlock()

			if g.flood && !flooding {
				flooding = true

				flood.Go(func() {
					if g.start != nil {
						select {
						case <-g.start:
						case <-stopped:
							return
						}
					}

					chunk := bytes.Repeat([]byte("x"), cmp.Or(g.chunk, 32<<10))
					for relay.WriteFrame(conn, relay.KindData, chunk) == nil {
						g.flooded.Add(int64(len(chunk)))
					}
				})
			}
		case relay.KindData:
			if flooding {
				continue
			}

			if err := relay.WriteFrame(conn, relay.KindData, frame.Payload); err != nil {
				return
			}

			line.Write(frame.Payload)

			// EACH WHOLE LINE, however many one frame carries.
			for {
				text := line.String()

				end := strings.IndexByte(text, '\n')
				if end < 0 {
					break
				}

				var status int
				if _, err := fmt.Sscanf(strings.TrimSpace(text[:end]), "later %d", &status); err == nil {
					<-g.speak

					if relay.WriteFrame(conn, relay.KindData, bytes.Repeat([]byte("y"), 300)) != nil ||
						relay.WriteFrame(conn, relay.KindData, []byte("z")) != nil {
						return
					}

					<-g.exitNow

					if err := relay.WriteFrame(conn, relay.KindExit, relay.ExitPayload(status)); err != nil {
						return
					}

					return
				}

				if _, err := fmt.Sscanf(strings.TrimSpace(text[:end]), "exit %d", &status); err == nil {
					if err := relay.WriteFrame(conn, relay.KindExit, relay.ExitPayload(status)); err != nil {
						return
					}

					return
				}

				line.Reset()
				line.WriteString(text[end+1:])
			}
		}
	}
}

func (g *fakeGuest) seen() [][2]uint16 {
	g.mu.Lock()
	defer g.mu.Unlock()

	return append([][2]uint16(nil), g.windows...)
}

// fakeTerminals opens a fake guest, or fails, noting whether Sessions had counted the
// terminal in by then.
type fakeTerminals struct {
	guest    *fakeGuest
	err      error
	opened   chan string
	sessions *fakeSessions
	// during runs while the guest is being reached.
	during func()

	mu      sync.Mutex
	counted []bool
}

func (f *fakeTerminals) Open(_ context.Context, lease string) (io.ReadWriteCloser, error) {
	if f.opened != nil {
		f.opened <- lease
	}

	if f.during != nil {
		f.during()
	}

	if f.sessions != nil {
		f.sessions.mu.Lock()
		counted := slices.Contains(f.sessions.began, lease)
		f.sessions.mu.Unlock()

		f.mu.Lock()
		f.counted = append(f.counted, counted)
		f.mu.Unlock()
	}

	if f.err != nil {
		return nil, f.err
	}

	ours, theirs := net.Pipe()
	go f.guest.serve(theirs)

	return ours, nil
}

// fakeSessions records what the gateway told it.
type fakeSessions struct {
	mu    sync.Mutex
	began []string
	ended chan bool
}

func newFakeSessions() *fakeSessions { return &fakeSessions{ended: make(chan bool, 16)} }

func (f *fakeSessions) Began(lease string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.began = append(f.began, lease)
}

func (f *fakeSessions) Ended(_ context.Context, _ string, exited bool) { f.ended <- exited }

// gateway is a running gateway on loopback and what it was given.
type gateway struct {
	server    *Server
	addr      string
	authority *fakeAuthority
	terminals *fakeTerminals
	sessions  *fakeSessions
	guest     *fakeGuest
	logs      *lockedBuffer
}

// lockedBuffer is a log the gateway writes while the test reads.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func startGateway(t *testing.T, keys []string, tune func(*Config)) *gateway {
	t.Helper()

	raw, err := NewHostKeyPEM()
	if err != nil {
		t.Fatal(err)
	}

	hostKey, err := ParseHostKey(raw)
	if err != nil {
		t.Fatal(err)
	}

	g := &gateway{
		authority: &fakeAuthority{admission: Admission{Login: "mona", UserID: 9, Keys: keys, Node: "n1", Tier: "t"}},
		guest:     &fakeGuest{},
		sessions:  newFakeSessions(),
		logs:      &lockedBuffer{},
	}
	g.terminals = &fakeTerminals{guest: g.guest, sessions: g.sessions}

	cfg := Config{HostKey: hostKey, Authority: g.authority, Terminals: g.terminals, Sessions: g.sessions,
		Log: slog.New(slog.NewJSONHandler(g.logs, nil)), HandshakeTimeout: 5 * time.Second}
	if tune != nil {
		tune(&cfg)
	}

	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	g.server = srv

	var listen net.ListenConfig

	ln, err := listen.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	g.addr = ln.Addr().String()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- srv.Serve(ctx, ln) }()

	t.Cleanup(func() {
		cancel()

		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the gateway did not return once stopped")
		}
	})

	return g
}

func dial(t *testing.T, addr, user string, signers ...ssh.Signer) (*ssh.Client, error) {
	t.Helper()

	return ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signers...)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	})
}

// terminal opens a pty and a shell, and answers what the guest writes back.
func terminal(t *testing.T, client *ssh.Client, rows, cols int) (*ssh.Session, io.WriteCloser, io.Reader) {
	t.Helper()

	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	if err := session.RequestPty("xterm", rows, cols, ssh.TerminalModes{}); err != nil {
		t.Fatalf("RequestPty: %v", err)
	}

	stdin, err := session.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}

	stdout, err := session.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := session.Shell(); err != nil {
		t.Fatalf("Shell: %v", err)
	}

	return session, stdin, stdout
}

func readUntil(t *testing.T, r io.Reader, want string) {
	t.Helper()

	got := make(chan error, 1)

	go func() {
		var seen bytes.Buffer

		buf := make([]byte, 256)

		for !strings.Contains(seen.String(), want) {
			n, err := r.Read(buf)
			seen.Write(buf[:n])

			if err != nil {
				got <- fmt.Errorf("read %q, then %w", seen.String(), err)

				return
			}
		}

		got <- nil
	}()

	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("never read %q", want)
	}
}

func waitEnded(t *testing.T, s *fakeSessions) bool {
	t.Helper()

	select {
	case exited := <-s.ended:
		return exited
	case <-time.After(10 * time.Second):
		t.Fatal("the gateway never said the terminal ended")

		return false
	}
}

// THE TRIGGERING USER'S KEY OPENS A TERMINAL: the window reaches the guest as a resize
// frame, what is typed comes back, and the shell's status reaches the client and tells
// Sessions the shell exited, which is what may end a hold.
func TestTheTriggeringUsersKeyOpensATerminal(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	g := startGateway(t, []string{"ssh-rsa AAAAnotthisone", line}, nil)

	client, err := dial(t, g.addr, testLease, signer)
	if err != nil {
		t.Fatalf("the listed key was refused: %v", err)
	}
	defer client.Close()

	session, stdin, stdout := terminal(t, client, 33, 111)

	if _, err := io.WriteString(stdin, "hello\n"); err != nil {
		t.Fatal(err)
	}

	readUntil(t, stdout, "hello")

	if windows := g.guest.seen(); len(windows) == 0 || windows[0] != [2]uint16{33, 111} {
		t.Errorf("the guest saw windows %v, want 33 rows by 111 first", windows)
	}

	if _, err := io.WriteString(stdin, "exit 7\n"); err != nil {
		t.Fatal(err)
	}

	err = session.Wait()
	if exit, ok := errors.AsType[*ssh.ExitError](err); !ok || exit.ExitStatus() != 7 {
		t.Errorf("the session ended %v, want the shell's status 7", err)
	}

	if !waitEnded(t, g.sessions) {
		t.Error("a shell that exited was told to Sessions as one that did not")
	}

	logs := g.logs.String()
	for _, want := range []string{`"login":"mona"`, `"github_user_id":"9"`, `"lease":"` + testLease + `"`,
		`"key":"` + ssh.FingerprintSHA256(signer.PublicKey()) + `"`} {
		if !strings.Contains(logs, want) {
			t.Errorf("the audit lines lack %s:\n%s", want, logs)
		}
	}

	if strings.Contains(logs, "hello") {
		t.Errorf("what the guest wrote reached the gateway's log:\n%s", logs)
	}
}

// A SHELL'S STATUS REACHES A CLIENT THROUGH A KEY EXCHANGE: during one the status and the
// channel's close are only queued, so a connection closed the moment they are would take them
// with it. The proxy holds what the client sends, so the key exchange the guest's output
// starts is still waited on when the guest exits, and lets it through only once the
// terminal's end has closed the channel, before it closes the connection: the key exchange
// then takes a round trip to finish, which only a gateway that waits for it gives it.
func TestAShellsStatusReachesAClientThroughAKeyExchange(t *testing.T) {
	t.Parallel()

	var (
		proxy    *proxy
		released atomic.Bool
	)

	signer, line := newKey(t)
	g := startGateway(t, []string{line}, func(c *Config) {
		c.rekeyThreshold = 256
		// A ROUND TRIP ON A LOADED MACHINE may take longer than the second a client is
		// given; the second itself is held by TestATerminalsEndWaitsAMomentForTheClientsClose.
		c.notice = 10 * time.Second
		c.closed = func() {
			if err := proxy.release(); err != nil {
				t.Error(err)
			}

			released.Store(true)
		}
	})
	g.guest.speak = make(chan struct{})
	g.guest.exitNow = make(chan struct{})
	proxy = freezingProxy(t, g.addr)

	client, err := dial(t, proxy.addr, testLease, signer)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	session, stdin, stdout := terminal(t, client, 24, 80)

	if _, err := io.WriteString(stdin, "later 3\n"); err != nil {
		t.Fatal(err)
	}

	readUntil(t, stdout, "later 3\n")

	go func() {
		//nolint:errcheck // what the guest writes after is taken so it never waits, and not read
		io.Copy(io.Discard, stdout)
	}()

	// THE GUEST'S OUTPUT PASSES THE THRESHOLD, and the write after it starts a key exchange
	// the client's held answer cannot finish: the gateway's offer of one is most of what it
	// sends.
	proxy.hold()

	before := proxy.received.Load()

	close(g.guest.speak)

	waitFor(t, "the gateway to offer a key exchange", func() bool {
		return proxy.received.Load()-before > keyExchangeOffer
	})

	close(g.guest.exitNow)

	err = session.Wait()
	if exit, ok := errors.AsType[*ssh.ExitError](err); !ok || exit.ExitStatus() != 3 {
		t.Fatalf("the session ended %v, want the shell's status 3", err)
	}

	if !waitEnded(t, g.sessions) {
		t.Error("a shell that exited was told as one that did not")
	}

	if !released.Load() {
		t.Error("the client's bytes were let through before the terminal's end, not by it")
	}
}

// A TERMINAL'S END WAITS A MOMENT FOR THE CLIENT'S CLOSE before it closes the connection,
// and no longer: what the end queued during a key exchange goes with a connection closed at
// once. Its guest is closed first, then the connection given the moment for reads and writes
// alike before the channel's close can wait on it, then the channel closed. The moment is the
// one it is given, never a second of its own.
func TestATerminalsEndWaitsAMomentForTheClientsClose(t *testing.T) {
	t.Parallel()

	const moment = 3 * time.Second

	for _, clientCloses := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			var steps endSteps

			guest, channel, conn := &fakeEnd{name: "guest", steps: &steps}, &fakeEnd{name: "channel", steps: &steps},
				&fakeEnd{name: "connection", steps: &steps}
			ended := make(chan struct{})
			start := time.Now()
			done := make(chan struct{})

			go func() {
				defer close(done)

				endTerminal(guest, channel, conn, ended, moment, func() { steps.add("told") })
			}()

			synctest.Wait()

			// NOTHING FATAL BEFORE THE JOIN, so a failure leaves nothing in the bubble waiting.
			want := []string{"guest closed", "connection deadline", "channel closed", "told"}
			if got := steps.so(); !slices.Equal(got, want) {
				t.Errorf("before the client's close the end did %v, want %v", got, want)
			}

			if want := start.Add(moment); !conn.deadline().Equal(want) {
				t.Errorf("the connection's deadline is %v, want %v", conn.deadline(), want)
			}

			// A CLIENT THAT NEVER CLOSES IS WAITED FOR UNTIL THE END RETURNS, so the bubble's
			// clock says when that was, shortened or lengthened alike.
			if clientCloses {
				close(ended)
			}

			<-done

			// EVERY STEP, ONCE, the connection closed last and nothing after it.
			if got, want := steps.so(), append(want, "connection closed"); !slices.Equal(got, want) {
				t.Errorf("the end did %v, want %v", got, want)
			}

			if took, want := time.Since(start), map[bool]time.Duration{true: 0, false: moment}[clientCloses]; took != want {
				t.Errorf("the client closing %t, the connection was closed after %v, want %v", clientCloses, took, want)
			}
		})
	}
}

// endSteps is what a terminal's end did, in order.
type endSteps struct {
	mu   sync.Mutex
	done []string
}

func (s *endSteps) add(step string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.done = append(s.done, step)
}

func (s *endSteps) so() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.done)
}

// fakeEnd is a guest, a channel or a connection a terminal's end closes, noting what was done
// to it.
type fakeEnd struct {
	name  string
	steps *endSteps

	mu    sync.Mutex
	until time.Time
}

func (f *fakeEnd) Close() error {
	f.steps.add(f.name + " closed")

	return nil
}

func (f *fakeEnd) SetDeadline(t time.Time) error {
	f.mu.Lock()
	f.until = t
	f.mu.Unlock()

	f.steps.add(f.name + " deadline")

	return nil
}

func (f *fakeEnd) deadline() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.until
}

// keyExchangeOffer is more than the guest's 301 bytes of output take in packets, and less
// than they and the gateway's offer of a key exchange do (x/crypto v0.57.0's, measured
// 2026-11-30 at 1,116 bytes with the output).
const keyExchangeOffer = 700

// A WRITER OWED TOO MUCH ABANDONS ITS CLIENT ONCE, and never makes its reader wait: what it
// is owed while its one send is blocked is queued up to its bound, and it ends once its
// reader closes it and the blocked send returns.
func TestAWriterOwedTooMuchAbandonsItsClientOnce(t *testing.T) {
	t.Parallel()

	var (
		wg        sync.WaitGroup
		abandoned atomic.Int32
		sent      atomic.Int32
	)

	stuck := make(chan struct{})
	w := newOwedWriter(&wg, func(int) {
		<-stuck
		sent.Add(1)
	}, func() { abandoned.Add(1) })

	// THE FIRST IS TAKEN BY THE BLOCKED SEND, the next maxRepliesOwed fill the queue.
	w.owe(0)
	waitFor(t, "the writer to take its first", func() bool { return len(w.owed) == 0 })

	for i := range maxRepliesOwed + 3 {
		w.owe(i + 1)
	}

	if n := abandoned.Load(); n != 1 {
		t.Errorf("a writer owed %d past its bound abandoned its client %d times, want once", 3, n)
	}

	w.close()
	close(stuck)
	wg.Wait()

	if n := sent.Load(); n != maxRepliesOwed+1 {
		t.Errorf("the writer sent %d, want the %d it held", n, maxRepliesOwed+1)
	}
}

// A STOPPING GATEWAY DOES NOT WAIT ON A CONNECTION FOR GOOD: one the SSH library has wedged
// never ends, and the join gives up on it and says so. A terminal whose guest is never
// reached stands in for it here.
func TestAStoppingGatewayDoesNotWaitOnAConnectionForGood(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	raw, err := NewHostKeyPEM()
	if err != nil {
		t.Fatal(err)
	}

	hostKey, err := ParseHostKey(raw)
	if err != nil {
		t.Fatal(err)
	}

	wedged := make(chan struct{})
	t.Cleanup(func() { close(wedged) })

	sessions := newFakeSessions()
	terminals := &fakeTerminals{guest: &fakeGuest{}, sessions: sessions, opened: make(chan string, 1),
		during: func() { <-wedged }}
	logs := &lockedBuffer{}

	srv, err := New(Config{HostKey: hostKey, Terminals: terminals, Sessions: sessions,
		Authority: &fakeAuthority{admission: Admission{Login: "mona", UserID: 9, Keys: []string{line}, Node: "n1",
			Tier: "t"}},
		Log: slog.New(slog.NewJSONHandler(logs, nil)), HandshakeTimeout: 5 * time.Second,
		joinWait: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}

	var listen net.ListenConfig

	ln, err := listen.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	go func() { served <- srv.Serve(ctx, ln) }()

	client, err := dial(t, ln.Addr().String(), testLease, signer)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		//nolint:errcheck // the shell is never answered; what matters is that it is asked
		session.Shell()
	}()

	<-terminals.opened

	cancel()

	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a stopping gateway waited on a connection that never ended")
	}

	if !strings.Contains(logs.String(), "did not end") {
		t.Errorf("the connection given up on was not said:\n%s", logs.String())
	}
}

// A CLIENT REFUSED CHANNELS THROUGH A KEY EXCHANGE CANNOT STOP THE GATEWAY: before any
// terminal, its refusals alone start a key exchange it never hears of, and a reader that
// waited on a refusal would stop the transport's own read, which then no deadline and no
// close could end. The gateway's cleanup fails the test if Serve does not return.
func TestAClientRefusedChannelsThroughAKeyExchangeCannotStopTheGateway(t *testing.T) {
	t.Parallel()

	var asked atomic.Int32

	// THE ASKING IS JOINED LAST, after the proxy's own cleanup has closed both of its
	// sockets: cleanups run last-registered-first, so this one, registered before the
	// proxy, runs after it. Joined before it, an OpenChannel whose request the deaf proxy
	// held stayed blocked on a far end still open, and the package ran to its 35-minute
	// timeout (#1142). Bounded, so a regression fails here, naming itself.
	var asking sync.WaitGroup

	t.Cleanup(func() {
		joined := make(chan struct{})

		go func() {
			asking.Wait()
			close(joined)
		}()

		select {
		case <-joined:
		case <-time.After(30 * time.Second):
			t.Error("a channel request was still asking 30 s after the client and the proxy closed")
		}
	})

	signer, line := newKey(t)
	g := startGateway(t, []string{line}, func(c *Config) {
		c.rekeyThreshold = 256
		// THE HANDSHAKE'S DEADLINE IS PAST THE TEST'S GUARD, so only the client's
		// abandonment can end the connection within it.
		c.HandshakeTimeout = time.Minute
		c.read = func(what string) {
			if what == "channel forward@billet" {
				asked.Add(1)
			}
		}
	})
	proxy := freezingProxy(t, g.addr)

	client, err := dial(t, proxy.addr, testLease, signer)
	if err != nil {
		t.Fatal(err)
	}

	proxy.deafen()

	t.Cleanup(func() { _ = client.Close() })

	for range maxRepliesOwed + 240 {
		asking.Go(func() {
			if channel, requests, err := client.OpenChannel("forward@billet", nil); err == nil {
				go ssh.DiscardRequests(requests)
				channel.Close()
			}
		})
	}

	// THE GATEWAY ENDS THE CONNECTION, having read on past what its writer can be owed: a
	// reader that waited on a refusal would have stopped reading, and abandoned nothing.
	ended := make(chan struct{})

	go func() {
		defer close(ended)

		//nolint:errcheck // how the connection ended is not what this waits for, only that it did
		client.Wait()
	}()

	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatalf("a client refused %d channels it never heard refused kept its connection (%d read)",
			maxRepliesOwed+240, asked.Load())
	}

	if n := asked.Load(); n <= maxRepliesOwed {
		t.Errorf("the gateway read %d asks before it ended the connection, want more than it can be owed", n)
	}
}

// ANOTHER KEY IS REFUSED, and no terminal is opened for it.
func TestAKeyTheUserDoesNotListIsRefused(t *testing.T) {
	t.Parallel()

	_, line := newKey(t)
	stranger, _ := newKey(t)
	g := startGateway(t, []string{line}, nil)
	g.terminals.opened = make(chan string, 1)

	if client, err := dial(t, g.addr, testLease, stranger); err == nil {
		client.Close()
		t.Fatal("a key the triggering user does not list was admitted")
	}

	if g.authority.count() == 0 {
		t.Error("the authority was never asked, so the refusal was not its")
	}

	select {
	case <-g.terminals.opened:
		t.Error("a terminal was opened for a refused key")
	default:
	}
}

// A USER NAME THAT IS NOT A LEASE ASKS NOTHING: a scanner trying names costs no read.
func TestAUserNameThatIsNotALeaseAsksNothing(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	g := startGateway(t, []string{line}, nil)

	for _, user := range []string{"root", strings.ToUpper(testLease), testLease + "0", "billet-" + testLease} {
		if client, err := dial(t, g.addr, user, signer); err == nil {
			client.Close()
			t.Errorf("%q was admitted", user)
		}
	}

	if n := g.authority.count(); n != 0 {
		t.Errorf("the authority was asked %d times about names that are not leases", n)
	}
}

// A STRANGER CANNOT FILL THE JOURNAL: connections turned away at their handshake are said a
// few a minute, and the rest counted.
func TestRefusalsAreSaidAFewAMinute(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	g := startGateway(t, []string{line}, nil)

	for range refusalsSaid + 10 {
		if client, err := dial(t, g.addr, "root", signer); err == nil {
			client.Close()
			t.Fatal("root was admitted")
		}
	}

	// A REFUSAL IS SAID AFTER THE CLIENT HEARS IT, so every one is waited for.
	waitFor(t, "every refusal to be said or counted", func() bool {
		g.server.mu.Lock()
		defer g.server.mu.Unlock()

		return g.server.refusalsSaidIn+g.server.refusalsUnsaid == refusalsSaid+10
	})

	if said := strings.Count(g.logs.String(), "was not admitted"); said != refusalsSaid {
		t.Errorf("%d refusals in a minute were said %d times, want %d", refusalsSaid+10, said, refusalsSaid)
	}
}

// A REFUSAL AND A COULD-NOT-TELL BOTH REFUSE, and the log says which.
func TestARefusalAndACouldNotTellBothRefuse(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)

	for name, err := range map[string]error{
		"refused":            fmt.Errorf("%w: the tier does not set debug.ssh", ErrRefused),
		"could not tell why": errors.New("the ledger did not answer"),
	} {
		g := startGateway(t, []string{line}, nil)
		g.authority.set(Admission{Login: "mona", UserID: 9, Keys: []string{line}}, err)

		if client, derr := dial(t, g.addr, testLease, signer); derr == nil {
			client.Close()
			t.Errorf("%s: admitted", name)
		}

		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(g.logs.String(), "not admitted") && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}

		if logs := g.logs.String(); !strings.Contains(logs, err.Error()) {
			t.Errorf("%s: the log does not say why:\n%s", name, logs)
		}
	}
}

// EVERYTHING BUT A TERMINAL IS REFUSED: a command, a subsystem, an environment, a port
// forward either way.
func TestEverythingButATerminalIsRefused(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	g := startGateway(t, []string{line}, nil)

	client, err := dial(t, g.addr, testLease, signer)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if _, err := client.Dial("tcp", "127.0.0.1:22"); err == nil {
		t.Error("a direct-tcpip channel was opened")
	}

	if ln, err := client.Listen("tcp", "127.0.0.1:0"); err == nil {
		ln.Close()
		t.Error("a remote port forward was accepted")
	}

	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}

	if err := session.Setenv("LC_ALL", "C"); err == nil {
		t.Error("an environment variable was accepted")
	}

	if err := session.RequestSubsystem("sftp"); err == nil {
		t.Error("the sftp subsystem was accepted")
	}

	if err := session.Start("id"); err == nil {
		t.Error("a command was run")
	}
}

// THE IDENTITY IS THE PROVED KEY'S: a client that offers a key nobody lists, then one
// the triggering user lists, is admitted as the second, and the audit names it.
func TestTheIdentityIsTheKeyTheClientProved(t *testing.T) {
	t.Parallel()

	unlisted, _ := newKey(t)
	listed, listedLine := newKey(t)
	g := startGateway(t, []string{listedLine}, nil)

	client, err := dial(t, g.addr, testLease, unlisted, listed)
	if err != nil {
		t.Fatalf("the listed key was refused: %v", err)
	}
	defer client.Close()

	session, stdin, _ := terminal(t, client, 24, 80)
	defer session.Close()

	if _, err := io.WriteString(stdin, "exit 0\n"); err != nil {
		t.Fatal(err)
	}

	if err := session.Wait(); err != nil {
		t.Errorf("a shell that exited 0 ended %v", err)
	}

	waitEnded(t, g.sessions)

	logs := g.logs.String()
	if !strings.Contains(logs, `"key":"`+ssh.FingerprintSHA256(listed.PublicKey())+`"`) ||
		strings.Contains(logs, ssh.FingerprintSHA256(unlisted.PublicKey())) {
		t.Errorf("the audit names a key the client was not admitted with:\n%s", logs)
	}
}

// PERMISSIONS ARE KEPT ONLY FOR THE KEY THEY WERE APPROVED FOR: the verified callback,
// which runs only once a signature is proved, refuses any whose key is another's. A client
// cannot stage this through the library, which binds them itself (a failed signature
// ends the connection, measured with x/crypto v0.57.0), so the callback is asked directly.
func TestPermissionsAreKeptOnlyForTheKeyTheyNamed(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	other, _ := newKey(t)

	raw, err := NewHostKeyPEM()
	if err != nil {
		t.Fatal(err)
	}

	hostKey, err := ParseHostKey(raw)
	if err != nil {
		t.Fatal(err)
	}

	s, err := New(Config{HostKey: hostKey, Authority: &fakeAuthority{admission: Admission{Login: "mona",
		UserID: 9, Keys: []string{line}}}, Terminals: &fakeTerminals{}, Sessions: newFakeSessions()})
	if err != nil {
		t.Fatal(err)
	}

	perms, err := s.approve(t.Context(), fakeMeta{user: testLease}, signer.PublicKey())
	if err != nil {
		t.Fatalf("approve: %v", err)
	}

	if _, err := s.verified(t.Context(), fakeMeta{user: testLease}, other.PublicKey(), perms, ""); err == nil {
		t.Error("permissions approved for one key were kept for another")
	}

	if _, err := s.verified(t.Context(), fakeMeta{user: testLease}, signer.PublicKey(), nil, ""); err == nil {
		t.Error("a key verified with no permissions was kept")
	}

	if got, err := s.verified(t.Context(), fakeMeta{user: testLease}, signer.PublicKey(), perms, ""); err != nil ||
		got != perms {
		t.Errorf("the key's own permissions were refused: %v", err)
	}

	// AND IT IS THE ONE EVERY CONNECTION'S HANDSHAKE RUNS.
	wired := s.sshConfig(t.Context(), nil).VerifiedPublicKeyCallback
	if wired == nil {
		t.Fatal("a connection's handshake runs no check after the signature")
	}

	if _, err := wired(fakeMeta{user: testLease}, other.PublicKey(), perms, ""); err == nil {
		t.Error("the handshake's callback kept permissions approved for another key")
	}
}

// fakeMeta is a connection as the callbacks see it.
type fakeMeta struct{ user string }

func (m fakeMeta) User() string        { return m.user }
func (fakeMeta) SessionID() []byte     { return []byte("session") }
func (fakeMeta) ClientVersion() []byte { return []byte("SSH-2.0-test") }
func (fakeMeta) ServerVersion() []byte { return []byte("SSH-2.0-billet") }
func (fakeMeta) RemoteAddr() net.Addr  { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }
func (fakeMeta) LocalAddr() net.Addr   { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2} }

// AUTHORIZE IS ASKED ONLY OF A PROVED KEY, never of one a client merely offers: what it reads
// costs what a stranger must not be able to spend. Its refusal turns the client away.
func TestAuthorizeIsAskedOnlyOfAProvedKey(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	stranger, _ := newKey(t)
	g := startGateway(t, []string{line}, nil)

	// A LISTED KEY THE CLIENT CANNOT SIGN WITH is admitted when offered and never
	// authorized: Admit answers the offer, and only a signature that verified is asked of
	// Authorize.
	unsigned := &unsigningSigner{Signer: signer}

	if client, err := dial(t, g.addr, testLease, unsigned); err == nil {
		client.Close()
		t.Fatal("a key the client could not sign with was admitted")
	}

	if !unsigned.asked.Load() || g.authority.count() == 0 {
		t.Fatalf("the listed key was not offered and admitted (signed %t, admitted %d times)", unsigned.asked.Load(),
			g.authority.count())
	}

	if got := g.authority.authorizations(); len(got) != 0 {
		t.Fatalf("Authorize was asked %d times for a key the client never signed with", len(got))
	}

	if client, err := dial(t, g.addr, testLease, stranger); err == nil {
		client.Close()
		t.Fatal("a key nobody lists was admitted")
	}

	if got := g.authority.authorizations(); len(got) != 0 {
		t.Fatalf("Authorize was asked %d times for a key nobody lists", len(got))
	}

	client, err := dial(t, g.addr, testLease, signer)
	if err != nil {
		t.Fatalf("the listed key was refused: %v", err)
	}

	client.Close()

	if got := g.authority.authorizations(); len(got) != 1 || got[0].Login != "mona" || got[0].UserID != 9 {
		t.Fatalf("Authorize was asked %+v for the proved key, want once for mona", got)
	}

	g.authority.setAuthorize(fmt.Errorf("%w: mona has read access, not write", ErrRefused))

	if client, err := dial(t, g.addr, testLease, signer); err == nil {
		client.Close()
		t.Error("a proved key Authorize refused was admitted")
	}

	waitFor(t, "the refusal to be logged", func() bool { return strings.Contains(g.logs.String(), "read access") })
}

// unsigningSigner offers a key and cannot sign with it.
type unsigningSigner struct {
	ssh.Signer

	asked atomic.Bool
}

func (s *unsigningSigner) Sign(io.Reader, []byte) (*ssh.Signature, error) {
	s.asked.Store(true)

	return nil, errors.New("this key cannot sign")
}

// A REFUSAL NEVER OVERTAKES THE SHELL'S ANSWER: a channel's replies name no request, so one
// sent while the guest is reached would be read as the shell's. Go's client never asks while
// a reply is owed, so the order is held here, where a client that does is staged.
func TestARefusalWaitsForTheShellsAnswer(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		replies []string
	)

	terminal := newTerminalRequests(func() { t.Error("a client owed three replies was abandoned") })
	terminal.reply = func(req *ssh.Request, ok bool) {
		mu.Lock()
		defer mu.Unlock()

		// A REPLY NAMES NO REQUEST: what the client reads is whether it is the shell's, which
		// is the first, and what it says.
		if req.Type != "shell" {
			replies = append(replies, fmt.Sprintf("a reply %t", ok))

			return
		}

		replies = append(replies, fmt.Sprintf("the shell's %t", ok))
	}

	requests := make(chan *ssh.Request)

	go terminal.serve(requests)
	go terminal.write()

	requests <- &ssh.Request{Type: "shell", WantReply: true}

	<-terminal.shell

	requests <- &ssh.Request{Type: "env", WantReply: true}
	requests <- &ssh.Request{Type: "exec", WantReply: true}
	// A REQUEST TAKEN SAYS THE ONE BEFORE IT WAS HANDLED.
	requests <- &ssh.Request{Type: "window-change"}

	mu.Lock()
	early := slices.Clone(replies)
	mu.Unlock()

	if len(early) != 0 {
		t.Fatalf("answered %v before the shell", early)
	}

	terminal.answer(true)

	waitFor(t, "the refusals to be sent", func() bool {
		mu.Lock()
		defer mu.Unlock()

		return len(replies) == 3
	})

	close(requests)
	<-terminal.ended
	<-terminal.written

	mu.Lock()
	defer mu.Unlock()

	if want := []string{"the shell's true", "a reply false", "a reply false"}; !slices.Equal(replies, want) {
		t.Errorf("answered %v, want %v", replies, want)
	}
}

// A CLIENT OWED TOO MANY REPLIES IS ABANDONED, and the reader never waits on the writer: a
// client that stops taking what it is sent and goes on asking would otherwise be remembered
// without end, or stop the reader behind the reply it cannot be sent.
func TestAClientOwedTooManyRepliesIsAbandoned(t *testing.T) {
	t.Parallel()

	var abandoned atomic.Int32

	terminal := newTerminalRequests(func() { abandoned.Add(1) })
	requests := make(chan *ssh.Request)

	// NO WRITER: every reply stays owed.
	go terminal.serve(requests)

	requests <- &ssh.Request{Type: "shell", WantReply: true}

	<-terminal.shell

	for range maxRepliesOwed + 5 {
		requests <- &ssh.Request{Type: "env", WantReply: true}
	}

	close(requests)
	<-terminal.ended

	if n := abandoned.Load(); n != 1 {
		t.Errorf("a client owed %d replies was abandoned %d times, want once", maxRepliesOwed+6, n)
	}
}

// THE BOUNDS HOLD: one VM takes no more terminals than its bound, and the gateway no
// more connections than its own.
func TestTheBoundsHold(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)

	perLease := startGateway(t, []string{line}, func(c *Config) { c.MaxPerLease = 1 })

	first, err := dial(t, perLease.addr, testLease, signer)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	terminal(t, first, 24, 80)

	second, err := dial(t, perLease.addr, testLease, signer)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	if _, err := second.NewSession(); err == nil || !strings.Contains(err.Error(), "as many terminals") {
		t.Errorf("a second terminal in a VM bound to one: %v", err)
	}

	whole := startGateway(t, []string{line}, func(c *Config) { c.MaxSessions = 1 })

	held, err := dial(t, whole.addr, testLease, signer)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	terminal(t, held, 24, 80)

	if more, err := dial(t, whole.addr, testLease, signer); err == nil {
		_, serr := more.NewSession()
		more.Close()

		if serr == nil {
			t.Error("a gateway bound to one connection opened a second terminal")
		}
	}
}

// ONE ADDRESS HOLDS NO MORE HANDSHAKES THAN ITS BOUND: a connection past it is closed at
// once, and the slot comes back when a connection that held one goes.
func TestOneAddressHoldsNoMoreHandshakesThanItsBound(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	g := startGateway(t, []string{line}, func(c *Config) { c.MaxPerSource = 1 })

	var d net.Dialer

	silent, err := d.DialContext(t.Context(), "tcp", g.addr)
	if err != nil {
		t.Fatal(err)
	}

	// THE SLOT IS TAKEN AT ACCEPT, which runs on the gateway's own goroutine: wait for it
	// rather than for a guessed time.
	waitFor(t, "the silent connection to be accepted", func() bool { return g.server.inHandshake() == 1 })

	if client, err := dial(t, g.addr, testLease, signer); err == nil {
		client.Close()
		t.Error("a connection past its address's bound was served")
	}

	silent.Close()

	waitFor(t, "the silent connection's slot to come back", func() bool { return g.server.inHandshake() == 0 })

	client, err := dial(t, g.addr, testLease, signer)
	if err != nil {
		t.Fatalf("the slot came back and the next connection was still refused: %v", err)
	}

	client.Close()
}

// THE GATEWAY'S HANDSHAKE BOUND: an address past its own bound is refused, below half the
// gateway's bound nobody is dropped, and at the bound everybody is.
func TestTheHandshakeBounds(t *testing.T) {
	t.Parallel()

	s := &Server{cfg: Config{MaxUnauthenticated: 8, MaxPerSource: 2}, bySource: map[string]int{}}

	for range 2 {
		if !s.beginHandshake("a") {
			t.Fatal("an address under its bound was refused")
		}
	}

	if s.beginHandshake("a") {
		t.Error("an address past its bound was admitted")
	}

	// UP TO HALF THE GATEWAY'S BOUND, every address under its own bound is admitted.
	for _, source := range []string{"b", "c"} {
		if !s.beginHandshake(source) {
			t.Errorf("%s was refused with %d of 8 in their handshake", source, s.handshakes)
		}
	}

	s.mu.Lock()
	s.handshakes = 8
	s.mu.Unlock()

	if s.beginHandshake("z") {
		t.Error("a gateway at its bound admitted another")
	}

	s.endHandshake("a")

	if s.bySource["a"] != 1 || s.handshakes != 7 {
		t.Errorf("an ended handshake left %d for its address and %d in all", s.bySource["a"], s.handshakes)
	}
}

// AN IPv6 SOURCE IS ITS /64, one host's usual allocation, and an IPv4 source its address.
func TestASourceIsAnAddressOrItsSlash64(t *testing.T) {
	t.Parallel()

	for remote, want := range map[string]string{
		"203.0.113.7:51000":          "203.0.113.7",
		"[2001:db8:1:2:aaaa::1]:22":  "2001:db8:1:2::/64",
		"[2001:db8:1:2:bbbb::9]:23":  "2001:db8:1:2::/64",
		"[2001:db8:1:3::1]:22":       "2001:db8:1:3::/64",
		"[::ffff:203.0.113.7]:51000": "203.0.113.7",
	} {
		addr, err := net.ResolveTCPAddr("tcp", remote)
		if err != nil {
			t.Fatal(err)
		}

		if got := sourceOf(fakeConn{remote: addr}); got != want {
			t.Errorf("%s is source %q, want %q", remote, got, want)
		}
	}

	// A LINK-LOCAL PEER'S ZONE IS NOT ITS ADDRESS: two addresses of one link-local /64 on one
	// interface are one source.
	for _, ip := range []string{"fe80::1:2:3:4", "fe80::aaaa:bbbb:cccc:dddd"} {
		addr := &net.TCPAddr{IP: net.ParseIP(ip), Port: 22, Zone: "eth9"}
		if got := sourceOf(fakeConn{remote: addr}); got != "fe80::/64" {
			t.Errorf("%s is source %q, want fe80::/64", addr, got)
		}
	}
}

// fakeConn is a connection that says where it is from.
type fakeConn struct {
	net.Conn

	remote net.Addr
}

func (c fakeConn) RemoteAddr() net.Addr { return c.remote }

// waitFor waits for a condition, failing at a generous bound.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("waited for %s", what)
		}

		time.Sleep(5 * time.Millisecond)
	}
}

// A HANDSHAKE THAT SAYS NOTHING IS CUT at its deadline.
func TestAHandshakeThatSaysNothingIsCut(t *testing.T) {
	t.Parallel()

	_, line := newKey(t)
	g := startGateway(t, []string{line}, func(c *Config) { c.HandshakeTimeout = 200 * time.Millisecond })

	var d net.Dialer

	conn, err := d.DialContext(t.Context(), "tcp", g.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Errorf("the connection was not closed by the gateway: %v", err)
	}
}

// A NAME THAT IS NOT A LEASE KEEPS THE KEY EXCHANGE'S BOUND: only a lease is asked about,
// so only a lease is given the handshake's longer time, and a stranger who offers a key under
// any other name and then says nothing holds a handshake slot no longer than one who never
// asked to authenticate.
func TestANameThatIsNotALeaseKeepsTheKeyExchangesBound(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	g := startGateway(t, []string{line}, func(c *Config) {
		c.keyExchange = 500 * time.Millisecond
		c.HandshakeTimeout = 20 * time.Second
	})

	// THE SECOND OFFER NEVER COMES: the client's key is refused, and its retry waits.
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })

	var offers atomic.Int32

	keys := func() ([]ssh.Signer, error) {
		if offers.Add(1) > 1 {
			<-hold

			return nil, errors.New("the test ended")
		}

		return []ssh.Signer{signer}, nil
	}

	go func() {
		client, err := ssh.Dial("tcp", g.addr, &ssh.ClientConfig{
			User:            "not-a-lease",
			Auth:            []ssh.AuthMethod{ssh.RetryableAuthMethod(ssh.PublicKeysCallback(keys), 2)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
			Timeout:         20 * time.Second,
		})
		if err == nil {
			_ = client.Close()
		}
	}()

	waitFor(t, "the client's second offer", func() bool { return offers.Load() > 1 })

	start := time.Now()

	waitFor(t, "the handshake to be cut", func() bool { return g.server.inHandshake() == 0 })

	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("a name that is not a lease held its handshake %v past its offer", took)
	}

	if n := g.authority.count(); n != 0 {
		t.Errorf("a name that is not a lease was asked about %d times", n)
	}
}

// A TERMINAL WHOSE ADMISSION LAPSES IS ENDED, and its shell did not exit, so no hold ends
// with it.
func TestATerminalWhoseAdmissionLapsesIsEnded(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	g := startGateway(t, []string{line}, func(c *Config) { c.Recheck = 50 * time.Millisecond })

	client, err := dial(t, g.addr, testLease, signer)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	session, _, _ := terminal(t, client, 24, 80)

	g.authority.set(Admission{Login: "mona", UserID: 9}, nil)

	done := make(chan error, 1)
	go func() { done <- session.Wait() }()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a terminal whose key was removed stayed open")
	}

	if waitEnded(t, g.sessions) {
		t.Error("a terminal ended for its admission was told as a shell that exited")
	}

	if logs := g.logs.String(); !strings.Contains(logs, "admission no longer holds") ||
		!strings.Contains(logs, "no longer listed") {
		t.Errorf("the terminal ended without its admission's lapse said:\n%s", logs)
	}
}

// A CLIENT THAT STOPS ANSWERING CANNOT KEEP A TERMINAL ITS ADMISSION NO LONGER HOLDS. A proxy
// between it and the gateway stops passing what the client sends, so no window adjustment
// and no close acknowledgement arrives; in the second case it stops reading the gateway as
// well, as a client would that stopped reading its socket, so the gateway's writes block in
// the connection itself. Admission lapses only once the guest's output has stalled, which
// is when a write is blocked. The guest and the terminal end all the same, and the end is
// told.
func TestAClientThatStopsAnsweringCannotOutliveItsAdmission(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		stopRead bool
		// rekey is how many bytes the gateway sends between key exchanges, zero for the
		// library's own: a client that never answers one leaves the gateway's writes
		// waiting on the library rather than on the socket, once the library holds as
		// many packets back as it may, which writes of chunk bytes reach long before the
		// client's window is spent. The flood then starts only once the proxy has stopped
		// the client answering, so the stall is the key exchange's and not the window's.
		rekey uint64
		chunk int
		// asks, when set, has the proxy pass what the client sends and discard what the
		// gateway does, rather than freeze: the client never hears of the key exchange,
		// and asks on through it, one thing it is owed a reply for and then many more, on
		// its terminal, of the connection, or for channels.
		asks string
	}{
		{name: "it withholds its window"},
		{name: "it stops reading its socket", stopRead: true},
		{name: "it never finishes a key exchange", rekey: 4 << 10, chunk: 16},
		{name: "it asks its terminal on through a key exchange", rekey: 4 << 10, chunk: 16, asks: "terminal"},
		{name: "it asks the connection on through a key exchange", rekey: 4 << 10, chunk: 16, asks: "global"},
		{name: "it asks for channels on through a key exchange", rekey: 4 << 10, chunk: 16, asks: "channel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var (
				readMu sync.Mutex
				read   []string
			)

			signer, line := newKey(t)
			g := startGateway(t, []string{line}, func(c *Config) {
				c.Recheck = 50 * time.Millisecond
				c.rekeyThreshold = tc.rekey
				c.read = func(what string) {
					readMu.Lock()
					defer readMu.Unlock()

					read = append(read, what)
				}
			})
			g.guest.flood = true
			g.guest.chunk = tc.chunk
			g.guest.ended = make(chan struct{}, 1)

			if tc.rekey > 0 {
				g.guest.start = make(chan struct{})
			}

			proxy := freezingProxy(t, g.addr)

			client, err := dial(t, proxy.addr, testLease, signer)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()

			session, _, _ := terminal(t, client, 24, 80)
			defer session.Close()

			if tc.asks != "" {
				proxy.deafen()
			} else {
				proxy.freeze(tc.stopRead)
			}

			if g.guest.start != nil {
				close(g.guest.start)
			}

			// THE GUEST'S OUTPUT STALLS ONLY WHEN A WRITE TO THE CLIENT IS BLOCKED: past the
			// window the client was given, the socket buffers between, which on loopback can
			// fill before a megabyte has passed, or the packets a key exchange holds back.
			waitFor(t, "the guest's output to stall", func() bool {
				before := g.guest.flooded.Load()
				time.Sleep(300 * time.Millisecond)

				return before > 0 && g.guest.flooded.Load() == before
			})

			if flooded := g.guest.flooded.Load(); tc.rekey > 0 && flooded > 256<<10 {
				t.Fatalf("the output stalled after %d bytes, past what a key exchange holds back: the window's stall",
					flooded)
			}

			if tc.asks != "" {
				// A REPLY OWED, THEN REQUESTS PAST EVERY QUEUE THE LIBRARY HAS, in that order,
				// which the gateway's own reading says: had the reader waited on the reply, the
				// transport would stop reading, and no deadline would end the terminal.
				var asking sync.WaitGroup

				t.Cleanup(func() {
					client.Close()
					asking.Wait()
				})

				owed, more := askers(client, session, tc.asks)

				asking.Go(owed.ask)

				waitFor(t, "the gateway to read the ask it owes a reply", func() bool {
					readMu.Lock()
					defer readMu.Unlock()

					return slices.Contains(read, owed.read)
				})

				for range more.times {
					if more.blocks {
						asking.Go(more.ask)
					} else {
						more.ask()
					}
				}

				// EVERY ASK READ BEFORE THE ADMISSION IS WITHDRAWN: past the library's queues,
				// and short of what a writer may be owed, so the terminal is ended by its
				// admission and not by its client's abandonment.
				waitFor(t, "the gateway to read every ask", func() bool {
					readMu.Lock()
					defer readMu.Unlock()

					n := 0

					for _, r := range read {
						if r == more.read {
							n++
						}
					}

					return n == more.times
				})
			}

			select {
			case <-g.sessions.ended:
				t.Fatal("the terminal ended before its admission was withdrawn")
			default:
			}

			g.authority.set(Admission{Login: "mona", UserID: 9}, nil)

			select {
			case <-g.guest.ended:
			case <-time.After(15 * time.Second):
				t.Fatal("the guest stream stayed open behind a client that stopped answering")
			}

			select {
			case exited := <-g.sessions.ended:
				if exited {
					t.Error("a terminal ended for its admission was told as a shell that exited")
				}
			case <-time.After(15 * time.Second):
				t.Fatal("the terminal of a client that stopped answering never ended, so its slots stay held")
			}
		})
	}
}

// asker is one way a client asks the gateway something: read is what the gateway reads it
// as, blocks says the ask waits for an answer it will never hear, and times is how often it
// is asked after the one owed a reply: past the library's queues of 16 a turn, and, for
// what is owed a reply, short of the 64 a writer may be owed.
type asker struct {
	ask    func()
	read   string
	blocks bool
	times  int
}

// askers is a thing to ask that is owed a reply, and a thing to ask many times after it,
// on the terminal, of the connection, or for a channel.
func askers(client *ssh.Client, session *ssh.Session, on string) (asker, asker) {
	resize := ssh.Marshal(struct{ Cols, Rows, Width, Height uint32 }{80, 24, 0, 0})

	switch on {
	case "terminal":
		return asker{ask: func() {
				//nolint:errcheck // its answer is never heard; it is asked to be owed
				session.SendRequest("env", true, ssh.Marshal(struct{ Name, Value string }{"A", "b"}))
			}, read: "terminal env", blocks: true}, asker{ask: func() {
				//nolint:errcheck // what matters is that it is sent
				session.SendRequest("window-change", false, resize)
			}, read: "terminal window-change", times: 100}
	case "global":
		return asker{ask: func() {
				//nolint:errcheck // its answer is never heard; it is asked to be owed
				client.SendRequest("owed@billet", true, nil)
			}, read: "global owed@billet", blocks: true}, asker{ask: func() {
				//nolint:errcheck // what matters is that it is sent
				client.SendRequest("more@billet", false, nil)
			}, read: "global more@billet", times: 100}
	default:
		open := func(kind string) func() {
			return func() {
				if channel, requests, err := client.OpenChannel(kind, nil); err == nil {
					go ssh.DiscardRequests(requests)
					channel.Close()
				}
			}
		}

		return asker{ask: open("owed@billet"), read: "channel owed@billet", blocks: true},
			asker{ask: open("more@billet"), read: "channel more@billet", blocks: true, times: 48}
	}
}

// proxy passes bytes both ways between a client and the gateway until frozen, after which
// it passes nothing more from the client, and, if told, reads nothing more from the
// gateway.
type proxy struct {
	addr     string
	frozen   chan struct{}
	stopRead atomic.Bool
	once     sync.Once
	// deaf, once set, has the proxy read what the gateway sends and pass none of it.
	deaf atomic.Bool
	// lag, when set, delays each write from the client by that many nanoseconds.
	lag atomic.Int64
	// received is how many bytes the gateway has sent.
	received atomic.Int64

	// holding has the client's bytes kept in held until release passes them to up, the
	// last connection to the gateway.
	mu      sync.Mutex
	holding bool
	held    []byte
	up      net.Conn
}

// deafen has the proxy pass what the client sends and discard what the gateway sends.
func (p *proxy) deafen() { p.deaf.Store(true) }

func (p *proxy) freeze(stopRead bool) {
	p.once.Do(func() {
		p.stopRead.Store(stopRead)
		close(p.frozen)
	})
}

// hold keeps what the client sends from here until release.
func (p *proxy) hold() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.holding = true
}

// release passes what was held and lets the client's bytes through again.
func (p *proxy) release() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.holding = false

	if len(p.held) == 0 {
		return nil
	}

	_, err := p.up.Write(p.held)
	p.held = nil

	return err
}

func freezingProxy(t *testing.T, target string) *proxy {
	t.Helper()

	var listen net.ListenConfig

	ln, err := listen.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	p := &proxy{addr: ln.Addr().String(), frozen: make(chan struct{})}

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))

	var wg sync.WaitGroup

	// EVERY SOCKET IS CLOSED AND EVERY COPY JOINED when the test ends.
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		wg.Wait()
	})

	wg.Go(func() {
		for {
			down, err := ln.Accept()
			if err != nil {
				return
			}

			var d net.Dialer

			up, err := d.DialContext(ctx, "tcp", target)
			if err != nil {
				_ = down.Close()

				return
			}

			p.mu.Lock()
			p.up = up
			p.mu.Unlock()

			var closing sync.Once

			closeBoth := func() {
				closing.Do(func() {
					_ = up.Close()
					_ = down.Close()
				})
			}

			stop := context.AfterFunc(ctx, closeBoth)

			wg.Go(func() {
				defer closeBoth()
				defer stop()

				p.pass(ctx, up, p.stopRead.Load, func(b []byte) error {
					p.received.Add(int64(len(b)))

					if p.deaf.Load() {
						return nil
					}

					_, err := down.Write(b)

					return err
				})
			})

			wg.Go(func() {
				defer closeBoth()

				p.pass(ctx, down, func() bool { return true }, func(b []byte) error {
					time.Sleep(time.Duration(p.lag.Load()))

					p.mu.Lock()
					defer p.mu.Unlock()

					if p.holding {
						p.held = append(p.held, b...)

						return nil
					}

					_, err := up.Write(b)

					return err
				})
			})
		}
	})

	return p
}

// pass reads from one socket and sends what it read on until either ends, or, once the proxy
// is frozen and stops says so, waits for ctx. WHAT IT READS ONCE FROZEN IS DROPPED, not
// passed: a read blocked when the freeze came returns the next packet, which may be the very
// one the freeze is meant to withhold, a close's acknowledgement among them.
func (p *proxy) pass(ctx context.Context, from net.Conn, stops func() bool, send func([]byte) error) {
	buf := make([]byte, 32<<10)

	frozen := func() bool {
		select {
		case <-p.frozen:
			return stops()
		default:
			return false
		}
	}

	for !frozen() {
		n, err := from.Read(buf)

		if frozen() {
			break
		}

		if n > 0 {
			if serr := send(slices.Clone(buf[:n])); serr != nil {
				return
			}
		}

		if err != nil {
			return
		}
	}

	<-ctx.Done()
}

// A CLIENT THAT KEEPS RESIZING WHILE ITS VM IS REACHED CANNOT STOP THE GATEWAY: the library
// hands a channel's requests over by a blocking send into a buffer of sixteen, so requests
// nothing reads after a VM could not be reached would leave the connection's goroutines, and
// a gateway stopping, waiting for good. The gateway's cleanup fails the test if Serve does
// not return.
func TestAClientResizingWhileItsVMIsReachedCannotStopTheGateway(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	sent := make(chan struct{})
	g := startGateway(t, []string{line}, func(c *Config) {
		terminals, ok := c.Terminals.(*fakeTerminals)
		if !ok {
			t.Fatal("the gateway's terminals are not the fake")
		}

		terminals.err = errors.New("the VM has gone")
		terminals.during = func() { <-sent }
	})

	client, err := dial(t, g.addr, testLease, signer)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	channel, requests, err := client.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}

	go ssh.DiscardRequests(requests)

	if _, err := channel.SendRequest("shell", false, nil); err != nil {
		t.Fatal(err)
	}

	resize := ssh.Marshal(struct{ Cols, Rows, Width, Height uint32 }{80, 24, 0, 0})

	for range 40 {
		if _, err := channel.SendRequest("window-change", false, resize); err != nil {
			t.Fatal(err)
		}
	}

	close(sent)

	// THE CONNECTION ENDS once its VM could not be reached.
	ended := make(chan struct{})

	go func() {
		defer close(ended)

		//nolint:errcheck // how the connection ended is not what this waits for, only that it did
		client.Wait()
	}()

	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("a terminal whose VM could not be reached kept its connection")
	}
}

// A CLIENT THAT GOES ENDS NO HOLD: a dropped link says nothing of whether anyone has
// finished looking.
func TestAClientThatGoesEndsNoHold(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	g := startGateway(t, []string{line}, nil)

	client, err := dial(t, g.addr, testLease, signer)
	if err != nil {
		t.Fatal(err)
	}

	terminal(t, client, 24, 80)
	client.Close()

	if waitEnded(t, g.sessions) {
		t.Error("a client that went was told as a shell that exited")
	}
}

// A VM THAT CANNOT BE REACHED REFUSES THE SHELL and says so, quoting nothing of why.
func TestAnUnreachableVMRefusesTheShell(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	g := startGateway(t, []string{line}, nil)
	g.terminals.err = errors.New("node n1 could not reach the guest: secret-ish detail")

	client, err := dial(t, g.addr, testLease, signer)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	session.Stderr = &stderr

	if err := session.Shell(); err == nil {
		t.Error("a shell was granted with no VM behind it")
	}

	if err := session.Wait(); err == nil {
		t.Error("a session with no VM behind it ended as a shell that exited 0")
	}

	if strings.Contains(stderr.String(), "secret-ish") {
		t.Errorf("the client was told the node's error: %q", stderr.String())
	}

	// COUNTED IN BEFORE THE GUEST WAS ASKED, AND OUT AGAIN, ending nothing.
	if waitEnded(t, g.sessions) {
		t.Error("a terminal that never opened was told as a shell that exited")
	}

	g.terminals.mu.Lock()
	counted := slices.Clone(g.terminals.counted)
	g.terminals.mu.Unlock()

	if !slices.Equal(counted, []bool{true}) {
		t.Errorf("the guest was asked for with the terminal counted %v, want counted first", counted)
	}
}

// A TERMINAL IS COUNTED BEFORE ITS GUEST IS REACHED, so a hold cannot end between the guest
// opening and the count, which would destroy the VM under a terminal just opened.
func TestATerminalIsCountedBeforeItsGuestIsReached(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	g := startGateway(t, []string{line}, nil)

	client, err := dial(t, g.addr, testLease, signer)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	session, stdin, _ := terminal(t, client, 24, 80)
	defer session.Close()

	if _, err := io.WriteString(stdin, "exit 0\n"); err != nil {
		t.Fatal(err)
	}

	if err := session.Wait(); err != nil {
		t.Errorf("the shell ended %v", err)
	}

	g.terminals.mu.Lock()
	counted := slices.Clone(g.terminals.counted)
	g.terminals.mu.Unlock()

	if !slices.Equal(counted, []bool{true}) {
		t.Errorf("the guest was reached with the terminal counted %v, want counted first", counted)
	}
}

// A CLIENT THAT STOPS READING WHILE ITS VM IS REACHED CANNOT HOLD ITS SLOT: the VM cannot be
// reached, the client reads nothing more, and the gateway counts the terminal out and gives
// the connection's slot back. WHAT THIS CANNOT SHOW: the noticeWait deadline set once the
// open returns is for a client whose window is already spent, and Go's client opens every
// channel with a 2 MiB window and the notice is a line, so here the write never waits; a
// mutant without that deadline passes this test.
func TestAClientThatStopsReadingWhileItsVMIsReachedGivesItsSlotBack(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)
	g := startGateway(t, []string{line}, nil)
	g.terminals.err = errors.New("nothing listening")

	proxy := freezingProxy(t, g.addr)
	g.terminals.during = func() { proxy.freeze(true) }

	client, err := dial(t, proxy.addr, testLease, signer)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}

	// THE SHELL'S ANSWER NEVER ARRIVES: the proxy stopped passing what the gateway writes, so
	// its answer is not waited for.
	shell := make(chan error, 1)

	go func() { shell <- session.Shell() }()

	waitFor(t, "the gateway to give the slot back", func() bool {
		return g.server.heldSessions() == 0 &&
			g.server.inHandshake() == 0 && len(g.sessions.ended) > 0
	})

	if exited := <-g.sessions.ended; exited {
		t.Error("a terminal that never opened was told as a shell that exited")
	}
}

// A HOST KEY RENDERS AS ITS FINGERPRINT through every path, and a key that will not parse
// is refused without quoting it.
func TestAHostKeyRendersOnlyItsFingerprint(t *testing.T) {
	t.Parallel()

	raw, err := NewHostKeyPEM()
	if err != nil {
		t.Fatal(err)
	}

	key, err := ParseHostKey(raw)
	if err != nil {
		t.Fatal(err)
	}

	secret := strings.Split(string(raw), "\n")[1]

	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "key", key)

	encoded, err := json.Marshal(struct{ Key HostKey }{key})
	if err != nil {
		t.Fatal(err)
	}

	for name, rendered := range map[string]string{
		"%v": fmt.Sprintf("[%v]", key), "%+v": fmt.Sprintf("%+v", key), "%#v": fmt.Sprintf("%#v", key),
		"%s": fmt.Sprintf("[%s]", key), "%q": fmt.Sprintf("%q", key), "a struct": fmt.Sprintf("%+v", struct{ K HostKey }{key}),
		"json": string(encoded), "slog": logged.String(),
	} {
		if strings.Contains(rendered, secret[:16]) || !strings.Contains(rendered, key.Fingerprint()) {
			t.Errorf("%s rendered %q", name, rendered)
		}
	}

	if _, err := ParseHostKey([]byte("-----BEGIN PRIVATE KEY-----\nc2VjcmV0LWJ5dGVz\n-----END PRIVATE KEY-----\n")); err == nil ||
		strings.Contains(err.Error(), "c2VjcmV0") {
		t.Errorf("a key that will not parse: %v", err)
	}

	if !strings.HasPrefix(key.Fingerprint(), "SHA256:") {
		t.Errorf("the fingerprint is %q, not OpenSSH's form", key.Fingerprint())
	}
}

// A HOST KEY BEHIND A PASSPHRASE IS REFUSED BY NAME: a service cannot type one, and saying so
// is what tells an operator which key to give it.
func TestAPassphraseProtectedHostKeyIsRefused(t *testing.T) {
	t.Parallel()

	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	block, err := ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte("a passphrase"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := ParseHostKey(pem.EncodeToMemory(block)); err == nil || !strings.Contains(err.Error(), "passphrase") {
		t.Errorf("a key behind a passphrase: %v", err)
	}
}

// A LEASE IS 32 LOWERCASE HEXADECIMAL DIGITS, and nothing else is asked about.
func TestIsLease(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]bool{
		testLease: true, strings.ToUpper(testLease): false, testLease[:31]: false, testLease + "0": false,
		"0123456789abcdef0123456789abcdeg": false, "": false, "root": false,
	} {
		if IsLease(name) != want {
			t.Errorf("IsLease(%q) = %v", name, !want)
		}
	}
}

// failingListener fails its first accepts, as a host out of descriptors does, then accepts.
type failingListener struct {
	net.Listener

	mu       sync.Mutex
	failures int
}

func (l *failingListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	failing := l.failures > 0
	if failing {
		l.failures--
	}
	l.mu.Unlock()

	if failing {
		return nil, errors.New("accept: too many open files")
	}

	return l.Listener.Accept()
}

// A FAILED ACCEPT IS NOT THE GATEWAY'S END: it pauses and accepts again, and a stop still
// closes the listener and returns.
func TestAFailedAcceptDoesNotStopTheGateway(t *testing.T) {
	t.Parallel()

	signer, line := newKey(t)

	raw, err := NewHostKeyPEM()
	if err != nil {
		t.Fatal(err)
	}

	hostKey, err := ParseHostKey(raw)
	if err != nil {
		t.Fatal(err)
	}

	sessions := newFakeSessions()
	srv, err := New(Config{HostKey: hostKey, Authority: &fakeAuthority{admission: Admission{Login: "mona", UserID: 9,
		Keys: []string{line}}}, Terminals: &fakeTerminals{guest: &fakeGuest{}}, Sessions: sessions,
		Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	var listen net.ListenConfig

	inner, err := listen.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ln := &failingListener{Listener: inner, failures: 3}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- srv.Serve(ctx, ln) }()

	client, err := dial(t, inner.Addr().String(), testLease, signer)
	if err != nil {
		t.Fatalf("the gateway stopped serving after a failed accept: %v", err)
	}

	client.Close()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve returned %v on a stop", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return once stopped")
	}

	if _, err := inner.Accept(); err == nil {
		t.Error("the listener was left open")
	}
}
