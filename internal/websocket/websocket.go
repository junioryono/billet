// Package websocket is billet's one WebSocket: the only importer of
// github.com/coder/websocket, which depguard holds, so the edge's relay endpoints
// (#511) and the clients that reach them (`billet ws attach`, #517) speak through
// one implementation: Dial is the client's half, Accept and Conn the edge's.
//
// ONE RELAY FRAME IS ONE BINARY MESSAGE (the attach contract agreed between #511
// and #517): a stream from Dial delivers each Write as one message, and relay's
// WriteFrame writes a frame with one Write; the server's Conn reads and writes a
// message at a time.
package websocket

import (
	"context"
	"errors"
	"io"
	"net/http"

	ws "github.com/coder/websocket"
)

// The close codes the edge's relay endpoints end a stream with, beyond the
// protocol's own (the attach contract, #511).
const (
	// CloseNormal follows the guest's exit.
	CloseNormal = 1000
	// CloseGoingAway is the edge shutting down.
	CloseGoingAway = 1001
	// CloseUnsupported is a text message or a frame of no known kind.
	CloseUnsupported = 1003
	// CloseAuthorisationEnded is the stream's grant ending: revoked, expired or
	// narrowed. A client refreshes its token and connects again once.
	CloseAuthorisationEnded = 4401
	// CloseMoved is the workspace no longer running where the stream reached it:
	// suspended, resumed elsewhere or stopped. A client reads the workspace again
	// and connects only if it runs.
	CloseMoved = 4409
	// CloseRelayLost is the relay to the guest reset, as a snapshot's restore resets
	// it. Connecting again, after a backoff, is normal.
	CloseRelayLost = 4502
)

// Stream is one connection as a byte stream, each Write one binary message.
type Stream struct {
	conn *ws.Conn
	io.ReadWriteCloser
}

// Dial connects to url, offering subprotocol, with header on the upgrade (a bearer
// token, a Cloudflare Access credential), through client. A refusal before the
// upgrade answers its response, whose body the caller reads and closes.
func Dial(ctx context.Context, url, subprotocol string, header http.Header, client *http.Client,
) (*Stream, *http.Response, error) {
	return dial(ctx, url, []string{subprotocol}, subprotocol, header, client, false)
}

// DialOffering is Dial offering every subprotocol in offered and requiring the server
// to take subprotocol, one of them: a browser session's live view offers its token so
// (#1022), and is answered with its own subprotocol alone. A redirect is never followed,
// since the offer would go with it, and a refused handshake's error names nothing it
// offered.
func DialOffering(ctx context.Context, url string, offered []string, subprotocol string, header http.Header,
	client *http.Client,
) (*Stream, *http.Response, error) {
	held := &http.Client{}
	if client != nil {
		copied := *client
		held = &copied
	}

	held.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return dial(ctx, url, offered, subprotocol, header, held, len(offered) > 1)
}

func dial(ctx context.Context, url string, offered []string, subprotocol string, header http.Header,
	client *http.Client, quiet bool,
) (*Stream, *http.Response, error) {
	conn, resp, err := ws.Dial(ctx, url, &ws.DialOptions{HTTPClient: client, HTTPHeader: header,
		Subprotocols: offered})
	if err != nil && quiet {
		return nil, resp, errors.New("websocket: the handshake was refused")
	}
	if err != nil {
		return nil, resp, err
	}

	if conn.Subprotocol() != subprotocol {
		_ = conn.Close(ws.StatusProtocolError, "the server did not take the subprotocol offered")

		// NO RESPONSE: the upgrade happened, and there is no refusal for a caller to read.
		return nil, nil, errors.New("websocket: the server did not take the subprotocol offered")
	}

	// THE STREAM OUTLIVES DIAL'S CONTEXT: a caller ends it by closing it. It reads a
	// message as a stream, never whole, so the library lifts its read limit for it, and a
	// frame of any size the server sends arrives (MessageLimit bounds the server's reads).
	return &Stream{conn: conn, ReadWriteCloser: ws.NetConn(context.WithoutCancel(ctx), conn, ws.MessageBinary)},
		resp, nil
}

// Close ends the stream normally.
func (s *Stream) Close() error {
	return s.conn.Close(ws.StatusNormalClosure, "")
}

// CloseCode is the code a stream's peer closed it with, found in the error a read
// of it answered; -1 when the error says no close.
func CloseCode(err error) int {
	return int(ws.CloseStatus(err))
}
