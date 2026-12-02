package websocket_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ws "github.com/coder/websocket"

	"github.com/junioryono/billet/internal/websocket"
)

// A MESSAGE WRITTEN FROM A READER IS WHOLE OR NEVER FINISHED: one whose reader ends short
// of the length it was given is left unfinished, and the peer, reading messages, reads
// none of it as a message, only the close that follows.
func TestAMessageFromAShortReaderIsNeverFinished(t *testing.T) {
	t.Parallel()

	wrote := make(chan error, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, "billet.test")
		if err != nil {
			wrote <- err

			return
		}

		wrote <- conn.WriteMessageFrom(r.Context(), []byte("head"), 10, strings.NewReader("abc"))

		conn.Close(websocket.CloseRelayLost, "the source ended short")
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	c, resp, err := ws.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &ws.DialOptions{
		Subprotocols: []string{"billet.test"}})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }() //nolint:errcheck // the test has read what it reads; a close it could not send changes nothing

	if err := <-wrote; err == nil {
		t.Error("a message from a reader that ended short was written without an error")
	}

	if kind, msg, err := c.Read(ctx); err == nil {
		t.Errorf("the peer read a %v message of %q, want none", kind, msg)
	} else if got := ws.CloseStatus(err); got != websocket.CloseRelayLost {
		t.Errorf("the peer's read ended with %v (%d), want the close that followed", err, got)
	}
}

// A MESSAGE WRITTEN FROM A READER THAT HAS IT ALL IS ONE MESSAGE: its head and then n
// bytes.
func TestAMessageFromAReaderIsOneMessage(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, "billet.test")
		if err != nil {
			return
		}

		if err := conn.WriteMessageFrom(r.Context(), []byte("head"), 3, strings.NewReader("abcdef")); err != nil {
			return
		}

		conn.Close(websocket.CloseNormal, "")
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	c, resp, err := ws.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &ws.DialOptions{
		Subprotocols: []string{"billet.test"}})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }() //nolint:errcheck // the test has read what it reads; a close it could not send changes nothing

	if _, msg, err := c.Read(ctx); err != nil || string(msg) != "headabc" {
		t.Errorf("the peer read %q (%v), want the head and three bytes", msg, err)
	}
}

// lateReader hands over all it has, and ends its caller's context as it does.
type lateReader struct {
	data   []byte
	cancel context.CancelFunc
}

func (r *lateReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}

	r.cancel()

	n := copy(p, r.data)
	r.data = r.data[n:]

	return n, nil
}

// A MESSAGE WHOSE BOUND PASSED AS ITS LAST BYTES CAME IS NEVER FINISHED: every byte of it
// arrived, but late, and the peer reads no message.
func TestAMessagePastItsBoundIsNeverFinished(t *testing.T) {
	t.Parallel()

	for range 10 {
		wrote := make(chan error, 1)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, "billet.test")
			if err != nil {
				wrote <- err

				return
			}

			write, cancel := context.WithCancel(r.Context())
			wrote <- conn.WriteMessageFrom(write, []byte("head"), 3, &lateReader{data: []byte("abc"), cancel: cancel})

			conn.Close(websocket.CloseRelayLost, "the frame came late")
		}))

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)

		c, resp, err := ws.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &ws.DialOptions{
			Subprotocols: []string{"billet.test"}})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}

		if err != nil {
			cancel()
			srv.Close()
			t.Fatal(err)
		}

		if err := <-wrote; err == nil {
			t.Error("a message past its bound was written without an error")
		}

		if kind, msg, err := c.Read(ctx); err == nil {
			t.Errorf("the peer read a %v message of %q, want none", kind, msg)
		}

		_ = c.CloseNow() //nolint:errcheck // the test has read what it reads
		cancel()
		srv.Close()
	}
}
