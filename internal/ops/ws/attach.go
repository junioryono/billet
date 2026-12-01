package ws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/relayterm"
	"github.com/junioryono/billet/internal/websocket"
	"github.com/junioryono/billet/internal/workspace"
)

// `billet ws attach`: a terminal in one of the person's running workspaces,
// through the edge's relay (#511). The contract, agreed between #511 and #517 and
// recorded on #511: GET /api/v1/workspaces/{id}/attach upgraded to a WebSocket
// with subprotocol billet.attach.v1, the person's bearer token (and Cloudflare
// Access's credential) on the upgrade, one relay frame per binary message, the
// window first. WHAT IT SHOWS IS THE GUEST'S, as `billet jobs attach` says.

// attachProtocol is the subprotocol the edge's attach endpoint speaks.
const attachProtocol = "billet.attach.v1"

// The reconnect rules: a relay that reset (a snapshot's restore resets it) is
// joined again after a backoff, a few times; a grant that ended is refreshed once.
const (
	relayRetries = 5
	relayBackoff = time.Second
	relayCeiling = 30 * time.Second
)

// errNotOffered is a control plane whose edge serves no attach yet.
var errNotOffered = errors.New("this control plane does not offer attach yet (#511)")

func attach(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws attach", env.Stdout)
	server := fs.String("server", "", "the control plane, when it must be the one signed in to")

	id, err := oneID(fs, args, "billet ws attach <workspace>")
	if err != nil {
		return err
	}

	cl, err := signedIn(ctx, env, *server)
	if err != nil {
		return err
	}

	tty, ok := env.Stdin.(*os.File)
	if !ok {
		tty = nil
	}
	pump := newInputPump(env.Stdin)
	defer pump.close()

	refreshed, lost := false, 0

	for {
		ws, err := cl.get(ctx, id)
		if err != nil {
			return err
		}
		if workspace.State(ws.State) != workspace.StateRunning {
			return fmt.Errorf("workspace %s is %s; attach reaches a running one", id, ws.State)
		}

		status, reached, err := cl.attachOnce(ctx, id, tty, pump, env.Stdout)

		// A SESSION THAT REACHED THE GUEST earns its reconnects again: a token's hour
		// ending a terminal, or a relay that reset, is no worse for the session before it.
		if reached {
			refreshed, lost = false, 0
		}

		if err == nil {
			if status != 0 {
				return &cli.ExitError{Code: status & 0xff}
			}

			return nil
		}

		// DROPPED BY THE CLOSE THAT ENDED A SESSION, never by a refusal before one began,
		// which sent nothing typed; a refusal that the workspace stopped is read as a move
		// only for joining it again.
		ended := endedBy(err)

		switch websocket.CloseCode(err) {
		case websocket.CloseRelayLost, websocket.CloseMoved, websocket.CloseAuthorisationEnded:
			// EVERY RECONNECT IS A BOUNDARY: what was typed before it, whether or not
			// it reached the guest, is never sent on to the next session as though
			// what came before it had arrived. It is dropped, and the person told.
			// What is typed after it is the next session's.
			pump.drop()
			fmt.Fprintf(env.Stderr, "\r\nbillet: what was typed as the session ended may not have reached the "+
				"workspace, and nothing waiting is sent on\r\n")
		}

		switch ended {
		case websocket.CloseRelayLost:
			lost++
			if lost > relayRetries {
				return errors.New("the relay to the workspace kept resetting; try again later")
			}

			fmt.Fprintf(env.Stderr, "\r\nbillet: the relay to the workspace reset; joining it again\r\n")

			if !sleep(ctx, min(relayBackoff<<(lost-1), relayCeiling)) {
				return ctx.Err()
			}
		case websocket.CloseMoved:
			// A MOVE IS JOINED AGAIN AS A RESET IS, after a backoff and a few times: an
			// edge that keeps saying moved is not followed forever.
			lost++
			if lost > relayRetries {
				return errors.New("the workspace kept moving; try again later")
			}

			fmt.Fprintf(env.Stderr, "\r\nbillet: the workspace moved; reading where it is\r\n")

			if !sleep(ctx, min(relayBackoff<<(lost-1), relayCeiling)) {
				return ctx.Err()
			}
		case websocket.CloseAuthorisationEnded:
			if refreshed {
				return errors.New("the control plane ended this attach's authorisation; run `billet ws login` again")
			}

			refreshed = true
			if _, err := cl.refresh(ctx, cl.creds.AccessToken); err != nil {
				return err
			}
		default:
			return err
		}
	}
}

// attachOnce joins one session, answering the shell's status, or how the stream
// ended, and whether it reached the guest.
func (c *client) attachOnce(ctx context.Context, id string, tty *os.File, pump *inputPump, out io.Writer,
) (int, bool, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return 0, false, err
	}

	header := http.Header{}
	header.Set("Authorization", "Bearer "+tok.Reveal())
	applyAccess(c.access, header)

	target := "wss" + strings.TrimPrefix(c.creds.Server, "https") + "/api/v1/workspaces/" + id + "/attach"
	if strings.HasPrefix(c.creds.Server, "http://") {
		target = "ws" + strings.TrimPrefix(c.creds.Server, "http") + "/api/v1/workspaces/" + id + "/attach"
	}

	stream, resp, err := websocket.Dial(ctx, target, attachProtocol, header, c.http)
	if err != nil {
		return 0, false, c.refusedUpgrade(resp, err, header)
	}
	defer stream.Close()

	in := pump.session()
	defer in.end()

	// REACHED ONLY ONCE THE GUEST SENT SOMETHING: an upgrade closed before the guest's
	// first frame earns no reconnects back.
	heard := &heardFrom{ReadWriteCloser: stream}

	status, err := relayterm.Terminal(ctx, tty, in, out, heard)
	if err != nil {
		return 0, heard.heard.Load(), err
	}

	return status, heard.heard.Load(), nil
}

// heardFrom is a stream that says whether anything was read from it.
type heardFrom struct {
	io.ReadWriteCloser

	heard atomic.Bool
}

func (h *heardFrom) Read(p []byte) (int, error) {
	n, err := h.ReadWriteCloser.Read(p)
	if n > 0 {
		h.heard.Store(true)
	}

	return n, err
}

// refusedUpgrade is an upgrade the edge, or Access, refused, in their words.
func (c *client) refusedUpgrade(resp *http.Response, err error, sent http.Header) error {
	// NO RESPONSE, OR ONE THAT UPGRADED, is no refusal to read: the dial's own
	// error says what went wrong.
	if resp == nil || resp.Body == nil || resp.StatusCode == http.StatusSwitchingProtocols {
		return unreached(c.creds.Server, err, sent)
	}
	defer resp.Body.Close()

	if accessIntercepted(resp) {
		return errBehindAccess
	}

	// AN ANSWER THAT CANNOT BE READ IS ITS STATUS ALONE.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		raw = nil
	}
	refused := refusalFrom(resp.StatusCode, raw, sent)

	// NOT OFFERED: the edge's own answer, or an edge from before attach, which knows
	// the workspace (it was just read) and no route to attach to it.
	if e, ok := errors.AsType[*apiError](refused); ok &&
		(e.code == "not_offered" || (e.status == http.StatusNotFound && e.message == apiwire.NoSuchRoute)) {
		return errNotOffered
	}

	return refused
}

// endedBy is the close code that ended an attach, and a move for a refusal that says
// the workspace stopped running between its read and the attach: the same news, told
// before the upgrade rather than after it.
func endedBy(err error) int {
	if e, ok := errors.AsType[*apiError](err); ok && e.status == http.StatusConflict {
		return websocket.CloseMoved
	}

	return websocket.CloseCode(err)
}

func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// inputPump is the one reader of what the person types, for every session of one
// attach: a terminal's read cannot be interrupted, so a session that ended would
// otherwise keep a reader that takes the next keystroke from the one that follows.
// What it reads waits in one queue, in order, for whichever session reads next.
//
// It begins reading only when the first session does, so nothing typed while the
// command signs in or dials is taken from the terminal, and holds at most
// maxQueued bytes: past that it stops reading until a session takes some. Its
// reader is never joined: a read of a terminal cannot be interrupted, and attach
// is the last thing its process does.
type inputPump struct {
	in    io.Reader
	start sync.Once

	mu     sync.Mutex
	queue  [][]byte
	queued int
	closed bool
	// ready is signalled when the queue gains a chunk or the input ends, room when
	// a session takes from it.
	ready chan struct{}
	room  chan struct{}
	stop  chan struct{}
	once  sync.Once
}

// maxQueued is how much typed input waits for a session at most.
const maxQueued = 64 << 10

func newInputPump(in io.Reader) *inputPump {
	return &inputPump{in: in, ready: make(chan struct{}, 1), room: make(chan struct{}, 1),
		stop: make(chan struct{})}
}

// close stops the pump reading once its current read returns.
func (p *inputPump) close() { p.once.Do(func() { close(p.stop) }) }

// drop forgets what waits: input typed after a chunk whose delivery is unknown is
// never sent on as though that chunk had arrived.
func (p *inputPump) drop() int {
	p.mu.Lock()
	n := p.queued
	p.queue, p.queued = nil, 0
	p.mu.Unlock()

	signal(p.room)

	return n
}

func (p *inputPump) read() {
	buf := make([]byte, 4096)

	for {
		p.mu.Lock()
		room := maxQueued - p.queued
		p.mu.Unlock()
		if room <= 0 {
			select {
			case <-p.room:
			case <-p.stop:
				return
			}

			continue
		}

		// NO MORE THAN THE ROOM LEFT, kept in a slice of its own size, so what waits
		// is at most maxQueued bytes, held in about that much memory.
		n, err := p.in.Read(buf[:min(len(buf), room)])

		p.mu.Lock()
		if n > 0 {
			p.queue = append(p.queue, append([]byte(nil), buf[:n]...))
			p.queued += n
		}
		if err != nil {
			p.closed = true
		}
		p.mu.Unlock()

		signal(p.ready)

		if err != nil {
			return
		}
	}
}

func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// pumpReader is one session's view of the pump: it reads until the session ends.
type pumpReader struct {
	p *inputPump
	// ended is the session's end, read and written under the pump's lock, so a
	// session that ends cannot then take from the queue; done wakes its waits.
	ended bool
	done  chan struct{}
	once  sync.Once
}

func (p *inputPump) session() *pumpReader {
	p.start.Do(func() { go p.read() })

	return &pumpReader{p: p, done: make(chan struct{})}
}

func (r *pumpReader) end() {
	r.p.mu.Lock()
	r.ended = true
	r.p.mu.Unlock()

	r.once.Do(func() { close(r.done) })
}

// Read takes from the front of the queue, never once its session has ended, so
// what one session left unread is the next one's, in the order it was typed.
func (r *pumpReader) Read(b []byte) (int, error) {
	for {
		r.p.mu.Lock()
		if r.ended {
			r.p.mu.Unlock()

			return 0, io.EOF
		}
		if len(r.p.queue) > 0 {
			n := copy(b, r.p.queue[0])
			if n == len(r.p.queue[0]) {
				r.p.queue = r.p.queue[1:]
			} else {
				r.p.queue[0] = r.p.queue[0][n:]
			}
			r.p.queued -= n
			more := len(r.p.queue) > 0
			r.p.mu.Unlock()

			signal(r.p.room)
			if more {
				// Another wait on the same signal may be the next session's.
				signal(r.p.ready)
			}

			return n, nil
		}
		closed := r.p.closed
		r.p.mu.Unlock()

		if closed {
			return 0, io.EOF
		}

		select {
		case <-r.done:
			return 0, io.EOF
		case <-r.p.ready:
		}
	}
}
