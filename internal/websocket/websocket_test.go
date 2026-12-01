package websocket_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/relay"
	"github.com/junioryono/billet/internal/websocket"
)

// A MESSAGE HOLDS A WHOLE FRAME at either end: the largest relay frame and its header fit
// the read limit both Accept and Dial set, which the library's own default does not.
func TestAMessageHoldsAWholeFrame(t *testing.T) {
	t.Parallel()

	var frame bytes.Buffer
	if err := relay.WriteFrame(&frame, relay.KindData, make([]byte, relay.MaxFrame)); err != nil {
		t.Fatal(err)
	}

	if frame.Len() != websocket.MessageLimit {
		t.Fatalf("the largest frame is %d bytes and a message holds %d", frame.Len(), websocket.MessageLimit)
	}

	type read struct {
		msg []byte
		err error
	}

	echoed := make(chan read, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, "billet.test")
		if err != nil {
			echoed <- read{err: err}

			return
		}
		defer conn.Close(websocket.CloseNormal, "")

		msg, err := conn.ReadMessage(r.Context())
		echoed <- read{msg: msg, err: err}

		if err == nil {
			_ = conn.WriteMessage(r.Context(), msg) //nolint:errcheck // what the client reads is what is judged
		}
	}))
	t.Cleanup(srv.Close)

	stream, _, err := websocket.Dial( //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
		t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http"), "billet.test", nil,
		srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()

	if _, err := stream.Write(frame.Bytes()); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-echoed:
		if got.err != nil || !bytes.Equal(got.msg, frame.Bytes()) {
			t.Fatalf("the server read %d bytes of a %d-byte frame: %v", len(got.msg), frame.Len(), got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server never read the frame")
	}

	f, err := relay.ReadFrame(stream)
	if err != nil || len(f.Payload) != relay.MaxFrame {
		t.Fatalf("the client read a frame of %d bytes, %v", len(f.Payload), err)
	}
}

// A HANDSHAKE OFFERS THE SUBPROTOCOL ONLY AS ONE ACCEPT WILL TAKE, NAMING IT EXACTLY: an
// HTTP/1.1 GET upgrading the connection to websocket, version 13, one key of sixteen bytes,
// and the subprotocol as written, so nothing the library would refuse after the stream
// opened passes.
func TestOnlyAHandshakeAcceptWillTakeOffersTheSubprotocol(t *testing.T) {
	t.Parallel()

	const key = "dGhlIHNhbXBsZSBub25jZQ=="

	for name, tc := range map[string]struct {
		edit   func(r *http.Request)
		offers bool
	}{
		"a handshake naming it": {offers: true},
		"among others":          {edit: func(r *http.Request) { r.Header.Set("Sec-WebSocket-Protocol", "other, billet.attach.v1") }, offers: true},
		"headers in any case": {edit: func(r *http.Request) {
			r.Header.Set("Connection", "keep-alive, upgrade")
			r.Header.Set("Upgrade", "WebSocket")
		}, offers: true},
		"the subprotocol otherwise": {edit: func(r *http.Request) { r.Header.Set("Sec-WebSocket-Protocol", "Billet.Attach.V1") }},
		"another subprotocol":       {edit: func(r *http.Request) { r.Header.Set("Sec-WebSocket-Protocol", "billet.attach.v2") }},
		"no subprotocol":            {edit: func(r *http.Request) { r.Header.Del("Sec-WebSocket-Protocol") }},
		"no upgrade":                {edit: func(r *http.Request) { r.Header.Set("Connection", "keep-alive") }},
		"an upgrade to another":     {edit: func(r *http.Request) { r.Header.Set("Upgrade", "h2c") }},
		"a HEAD":                    {edit: func(r *http.Request) { r.Method = http.MethodHead }},
		"HTTP/1.0":                  {edit: func(r *http.Request) { r.ProtoMajor, r.ProtoMinor = 1, 0 }},
		"another version":           {edit: func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "8") }},
		"no key":                    {edit: func(r *http.Request) { r.Header.Del("Sec-WebSocket-Key") }},
		"a key that is not base64":  {edit: func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", "not a key!") }},
		"a key of another length":   {edit: func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", "c2hvcnQ=") }},
		"two keys":                  {edit: func(r *http.Request) { r.Header.Add("Sec-WebSocket-Key", key) }},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", key)
		r.Header.Set("Sec-WebSocket-Protocol", "billet.attach.v1")

		if tc.edit != nil {
			tc.edit(r)
		}

		if got := websocket.Offers(r, "billet.attach.v1"); got != tc.offers {
			t.Errorf("%s: offers %t, want %t", name, got, tc.offers)
		}
	}
}

// A CLOSE TO A PEER THAT NEVER ANSWERS IT ENDS WITHIN ITS BOUND: the connection the
// upgrade took over is closed under the library, whose own forced close waits for a close
// it has begun.
func TestACloseNobodyAnswersEndsWithinItsBound(t *testing.T) {
	restore := websocket.ShortenCloseWait(300 * time.Millisecond)
	defer restore()

	closed := make(chan time.Duration, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, "billet.test")
		if err != nil {
			return
		}

		began := time.Now()
		conn.Close(websocket.CloseAuthorisationEnded, "the authorisation ended")
		closed <- time.Since(began)
	}))
	t.Cleanup(srv.Close)

	// THE CLIENT NEVER READS, so the server's close is never answered.
	stream, _, err := websocket.Dial( //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
		t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http"), "billet.test", nil, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()

	select {
	case took := <-closed:
		if took > 3*time.Second {
			t.Errorf("a close nobody answered took %s, past its bound", took)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a close nobody answered never ended")
	}
}
