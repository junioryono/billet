package websocket

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	ws "github.com/coder/websocket"
)

// MessageLimit is the most one message a server reads holds: one relay frame of
// 64 KiB and its five-byte header (relay.MaxFrame, which a test holds this to). The
// library's own default, 32 KiB, is smaller than a frame a client may send; a
// client's Stream reads a message as a stream, and needs no limit.
const MessageLimit = 64<<10 + 5

// closeWait bounds a close's handshake: a peer that does not answer it has its
// connection closed under it.
const closeWait = 5 * time.Second

// ErrText is a text message, which no billet stream carries.
var ErrText = errors.New("websocket: a text message, where billet's streams carry only binary ones")

// Conn is the server's end of an accepted connection, read and written one message
// at a time.
type Conn struct {
	conn *ws.Conn
}

// Offers says r is an upgrade to a WebSocket that offers subprotocol: what the caller
// asks before it opens anything for the stream, so every refusal is an ordinary
// answer.
func Offers(r *http.Request, subprotocol string) bool {
	if !headerHas(r.Header, "Connection", "upgrade") || !headerHas(r.Header, "Upgrade", "websocket") {
		return false
	}

	return headerHas(r.Header, "Sec-WebSocket-Protocol", subprotocol)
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
	conn, err := ws.Accept(w, r, &ws.AcceptOptions{Subprotocols: []string{subprotocol}, InsecureSkipVerify: true})
	if err != nil {
		return nil, err
	}

	if conn.Subprotocol() != subprotocol {
		_ = conn.CloseNow() //nolint:errcheck // the stream was never the caller's

		return nil, errors.New("websocket: the client took no subprotocol billet speaks")
	}

	conn.SetReadLimit(MessageLimit)

	return &Conn{conn: conn}, nil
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

// Close ends the stream with code and reason, which are billet's words, never a
// peer's: within closeWait, after which the connection is closed under a peer that
// did not answer.
func (c *Conn) Close(code int, reason string) {
	done := make(chan struct{})

	go func() {
		defer close(done)

		_ = c.conn.Close(ws.StatusCode(code), reason)
	}()

	wait := time.NewTimer(closeWait)
	defer wait.Stop()

	select {
	case <-done:
	case <-wait.C:
		_ = c.conn.CloseNow() //nolint:errcheck // the stream ends either way

		<-done
	}
}
