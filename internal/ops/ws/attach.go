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
	"time"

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

	refreshed, lost := false, 0

	for {
		ws, err := cl.get(ctx, id)
		if err != nil {
			return err
		}
		if workspace.State(ws.State) != workspace.StateRunning {
			return fmt.Errorf("workspace %s is %s; attach reaches a running one", id, ws.State)
		}

		status, err := cl.attachOnce(ctx, id, tty, pump, env.Stdout)
		if err == nil {
			if status != 0 {
				return &cli.ExitError{Code: status & 0xff}
			}

			return nil
		}

		switch websocket.CloseCode(err) {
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
			fmt.Fprintf(env.Stderr, "\r\nbillet: the workspace moved; reading where it is\r\n")
		case websocket.CloseAuthorisationEnded:
			if refreshed {
				return errors.New("the control plane ended this attach's authorisation; run `billet ws login` again")
			}

			refreshed = true
			cl.creds.AccessExpiresAt = time.Time{}
		default:
			return err
		}
	}
}

// attachOnce joins one session, answering the shell's status, or how the stream
// ended.
func (c *client) attachOnce(ctx context.Context, id string, tty *os.File, pump *inputPump, out io.Writer,
) (int, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return 0, err
	}

	header := http.Header{}
	header.Set("Authorization", "Bearer "+tok.Reveal())
	c.access.apply(header)

	target := "wss" + strings.TrimPrefix(c.creds.Server, "https") + "/api/v1/workspaces/" + id + "/attach"
	if strings.HasPrefix(c.creds.Server, "http://") {
		target = "ws" + strings.TrimPrefix(c.creds.Server, "http") + "/api/v1/workspaces/" + id + "/attach"
	}

	stream, resp, err := websocket.Dial(ctx, target, attachProtocol, header, c.http)
	if err != nil {
		return 0, c.refusedUpgrade(resp, err)
	}
	defer stream.Close()

	in := pump.session()
	defer in.end()

	status, err := relayterm.Terminal(ctx, tty, in, out, stream)
	if err != nil {
		return 0, err
	}

	return status, nil
}

// refusedUpgrade is an upgrade the edge, or Access, refused, in their words.
func (c *client) refusedUpgrade(resp *http.Response, err error) error {
	if resp == nil {
		return fmt.Errorf("reach %s: %w", c.creds.Server, err)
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
	refused := refusalFrom(resp.StatusCode, raw)

	// NOT OFFERED: the edge's own answer, or an edge from before attach, which knows
	// the workspace (it was just read) and no route to attach to it.
	if e, ok := errors.AsType[*apiError](refused); ok &&
		(e.code == "not_offered" || (e.status == http.StatusNotFound && e.message == "no such route")) {
		return errNotOffered
	}

	return refused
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
type inputPump struct {
	chunks chan []byte

	mu   sync.Mutex
	left []byte
}

func newInputPump(in io.Reader) *inputPump {
	p := &inputPump{chunks: make(chan []byte)}

	go func() {
		defer close(p.chunks)

		for {
			buf := make([]byte, 4096)

			n, err := in.Read(buf)
			if n > 0 {
				p.chunks <- buf[:n]
			}
			if err != nil {
				return
			}
		}
	}()

	return p
}

// pumpReader is one session's view of the pump: it reads until the session ends.
type pumpReader struct {
	p    *inputPump
	done chan struct{}
	once sync.Once
	rest []byte
}

func (p *inputPump) session() *pumpReader {
	return &pumpReader{p: p, done: make(chan struct{})}
}

func (r *pumpReader) end() { r.once.Do(func() { close(r.done) }) }

func (r *pumpReader) Read(b []byte) (int, error) {
	if len(r.rest) == 0 {
		r.p.mu.Lock()
		r.rest, r.p.left = r.p.left, nil
		r.p.mu.Unlock()
	}

	if len(r.rest) == 0 {
		select {
		case <-r.done:
			return 0, io.EOF
		case chunk, ok := <-r.p.chunks:
			if !ok {
				return 0, io.EOF
			}

			// A KEYSTROKE TAKEN AS ITS SESSION ENDED is kept for the next one.
			select {
			case <-r.done:
				r.p.mu.Lock()
				r.p.left = append(r.p.left, chunk...)
				r.p.mu.Unlock()

				return 0, io.EOF
			default:
			}

			r.rest = chunk
		}
	}

	n := copy(b, r.rest)
	r.rest = r.rest[n:]

	return n, nil
}
