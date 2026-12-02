package websocket

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ws "github.com/coder/websocket"
)

// MessageLimit is the most one message a server reads holds: one relay frame of
// 64 KiB and its five-byte header (relay.MaxFrame, which a test holds this to). The
// library's own default, 32 KiB, is smaller than a frame a client may send, and a larger
// message is closed by the library with 1009; a client's Stream reads a message as a
// stream, and needs no limit.
const MessageLimit = 64<<10 + 5

// closeWait bounds a close's handshake: a peer that does not answer it has its
// connection closed under it. A variable so a test may shorten it.
var closeWait atomic.Int64 // a time.Duration; a test shortens it while another's close reads it

func init() { closeWait.Store(int64(5 * time.Second)) }

// ErrText is a text message, which no billet stream carries.
var ErrText = errors.New("websocket: a text message, where billet's streams carry only binary ones")

// Conn is the server's end of an accepted connection, read and written one message
// at a time.
type Conn struct {
	conn *ws.Conn
	// raw is the connection the upgrade took over, closed under the library when a
	// close's handshake outlasts closeWait: the library's own forced close waits for
	// a close it has begun.
	raw net.Conn
}

// Offers says r is a WebSocket handshake Accept will take, offering exactly
// subprotocol: HTTP/1.1, a GET, a connection upgrade to websocket, version 13 and one
// well-formed key. What the caller asks before it opens anything for the stream, so
// every refusal is an ordinary answer, never the library's own after the stream opened.
func Offers(r *http.Request, subprotocol string) bool {
	if !r.ProtoAtLeast(1, 1) || r.Method != http.MethodGet {
		return false
	}

	// NO BODY: the hijack would wait on one before the stream began, past every bound.
	if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
		return false
	}

	if !headerHas(r.Header, "Connection", "upgrade") || !headerHas(r.Header, "Upgrade", "websocket") {
		return false
	}

	if versions := r.Header.Values("Sec-WebSocket-Version"); len(versions) != 1 || versions[0] != "13" {
		return false
	}

	keys := r.Header.Values("Sec-WebSocket-Key")
	if len(keys) != 1 {
		return false
	}

	if key, err := base64.StdEncoding.DecodeString(keys[0]); err != nil || len(key) != 16 {
		return false
	}

	// THE SUBPROTOCOL EXACTLY: a token is compared as written, and the library names the
	// one it took in the client's own spelling.
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for item := range strings.SplitSeq(v, ",") {
			if strings.TrimSpace(item) == subprotocol {
				return true
			}
		}
	}

	return false
}

// headerHas says one of h's values for name, a comma-separated list, holds token,
// compared without case.
func headerHas(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for item := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(item), token) {
				return true
			}
		}
	}

	return false
}

// Accept upgrades r, which the caller has authorised in full and checked with
// Offers, to a WebSocket speaking subprotocol and nothing else. THE CALLER JUDGES
// THE ORIGIN: on the control plane a request's Host decides nothing, so the
// library's own comparison of the two is off.
func Accept(w http.ResponseWriter, r *http.Request, subprotocol string) (*Conn, error) {
	hw := &hijackKept{ResponseWriter: w}

	// THE SUBPROTOCOL AS BILLET SPELLS IT, alone: the library takes the first offer that
	// matches without case and answers in its spelling, which Offers has already found
	// exactly.
	offered := r.Clone(r.Context())
	offered.Header.Set("Sec-WebSocket-Protocol", subprotocol)

	conn, err := ws.Accept(hw, offered, &ws.AcceptOptions{Subprotocols: []string{subprotocol},
		InsecureSkipVerify: true})
	if err != nil {
		return nil, err
	}

	if conn.Subprotocol() != subprotocol {
		_ = conn.CloseNow() //nolint:errcheck // the stream was never the caller's

		return nil, errors.New("websocket: the client took no subprotocol billet speaks")
	}

	conn.SetReadLimit(MessageLimit)

	return &Conn{conn: conn, raw: hw.taken()}, nil
}

// hijackKept is a response writer that keeps the connection its hijack hands over.
type hijackKept struct {
	http.ResponseWriter

	mu   sync.Mutex
	conn net.Conn
}

func (h *hijackKept) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(h.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}

	h.mu.Lock()
	h.conn = conn
	h.mu.Unlock()

	return conn, rw, nil
}

func (h *hijackKept) taken() net.Conn {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.conn
}

// ReadMessage is the next binary message; a text message is ErrText.
func (c *Conn) ReadMessage(ctx context.Context) ([]byte, error) {
	kind, p, err := c.conn.Read(ctx)
	if err != nil {
		return nil, err
	}

	if kind != ws.MessageBinary {
		return nil, ErrText
	}

	return p, nil
}

// WriteMessage writes p as one binary message.
func (c *Conn) WriteMessage(ctx context.Context, p []byte) error {
	return c.conn.Write(ctx, ws.MessageBinary, p)
}

// WriteMessageFrom writes one binary message of head and then n bytes read from r,
// copied through a bounded buffer rather than held whole: a message as large as its
// sender may make costs a copy's buffer, not its size. ctx bounds the whole message,
// what is read for it included, and may, asked last, says whether it may still be
// finished: an answer other than nil leaves it unfinished, and is returned.
func (c *Conn) WriteMessageFrom(ctx context.Context, head []byte, n int64, r io.Reader, may func() error) error {
	w, err := c.conn.Writer(ctx, ws.MessageBinary)
	if err != nil {
		return err
	}

	if _, err := w.Write(head); err != nil {
		return err
	}

	// A SHORT READ LEAVES THE MESSAGE UNFINISHED, never finished short: the caller closes
	// the connection, and the peer never reads a message whose own length promised more.
	if _, err := io.CopyN(w, r, n); err != nil {
		return err
	}

	// A MESSAGE PAST ITS BOUND, OR ONE ITS CALLER MAY NO LONGER SEND, IS NEVER FINISHED
	// either, though every byte of it came.
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := may(); err != nil {
		return err
	}

	return w.Close()
}

// Close ends the stream with code and reason, which are billet's words, never a
// peer's: within closeWait, after which the connection the upgrade took over is closed
// under a peer that did not answer, and the handshake is joined.
func (c *Conn) Close(code int, reason string) {
	c.CloseBy(code, reason, time.Now().Add(CloseWait()))
}

// CloseBy is Close with the handshake's bound an instant, so a close that follows other
// work shares that work's bound rather than starting its own.
func (c *Conn) CloseBy(code int, reason string, deadline time.Time) {
	done := make(chan struct{})

	go func() {
		defer close(done)

		_ = c.conn.Close(ws.StatusCode(code), reason)
	}()

	wait := time.NewTimer(time.Until(deadline))
	defer wait.Stop()

	select {
	case <-done:
		return
	case <-wait.C:
	}

	// THE TRANSPORT UNDER TLS, which closes without writing TLS's own close to a peer that
	// stopped reading.
	raw := c.raw
	if t, ok := raw.(*tls.Conn); ok {
		raw = t.NetConn()
	}

	if raw != nil {
		_ = raw.Close()
	}

	<-done
}

// CloseWait is how long a close's handshake may take before the connection is closed
// under it.
func CloseWait() time.Duration { return time.Duration(closeWait.Load()) }
