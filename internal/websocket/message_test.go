package websocket_test

import (
	"context"
	"errors"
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

		wrote <- conn.WriteMessageFrom(r.Context(), []byte("head"), 10, strings.NewReader("abc"), mayFinish)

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

		if err := conn.WriteMessageFrom(r.Context(), []byte("head"), 3, strings.NewReader("abcdef"), mayFinish); err != nil {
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

// mayFinish lets every message finish.
func mayFinish() error { return nil }

// A MESSAGE ITS CALLER MAY NO LONGER FINISH IS NEVER FINISHED, though every byte of it
// came: the refusal is returned, and the peer reads no message, only the close that
// follows.
func TestAMessageItsCallerMayNotFinishIsNeverFinished(t *testing.T) {
	t.Parallel()

	refused := errors.New("the view ended")
	wrote := make(chan error, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, "billet.test")
		if err != nil {
			wrote <- err

			return
		}

		wrote <- conn.WriteMessageFrom(r.Context(), []byte("head"), 3, strings.NewReader("abc"),
			func() error { return refused })

		conn.Close(websocket.CloseAuthorisationEnded, "the view ended")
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

	if err := <-wrote; !errors.Is(err, refused) {
		t.Errorf("a message its caller may not finish was written with %v, want the refusal", err)
	}

	if kind, msg, err := c.Read(ctx); err == nil {
		t.Errorf("the peer read a %v message of %q, want none", kind, msg)
	} else if got := ws.CloseStatus(err); got != websocket.CloseAuthorisationEnded {
		t.Errorf("the peer's read ended with %v (%d), want the close that followed", err, got)
	}
}
