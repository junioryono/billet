package websocket_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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

	echoed := make(chan []byte, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, "billet.test")
		if err != nil {
			return
		}

		msg, err := conn.ReadMessage(r.Context())
		if err != nil {
			return
		}

		echoed <- msg

		if err := conn.WriteMessage(r.Context(), msg); err != nil {
			return
		}

		conn.Close(websocket.CloseNormal, "")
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

	if got := <-echoed; !bytes.Equal(got, frame.Bytes()) {
		t.Fatalf("the server read %d bytes of a %d-byte frame", len(got), frame.Len())
	}

	f, err := relay.ReadFrame(stream)
	if err != nil || len(f.Payload) != relay.MaxFrame {
		t.Fatalf("the client read a frame of %d bytes, %v", len(f.Payload), err)
	}
}

// AN UPGRADE OFFERS THE SUBPROTOCOL ONLY AS A WEBSOCKET UPGRADE NAMING IT, compared as the
// headers' lists are, without case.
func TestOnlyAnUpgradeNamingTheSubprotocolOffersIt(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		connection, upgrade, protocol string
		offers                        bool
	}{
		"an upgrade naming it":         {"Upgrade", "websocket", "billet.attach.v1", true},
		"among others, in any case":    {"keep-alive, upgrade", "WebSocket", "other, billet.attach.v1", true},
		"another subprotocol":          {"Upgrade", "websocket", "billet.attach.v2", false},
		"none":                         {"Upgrade", "websocket", "", false},
		"no upgrade of the connection": {"keep-alive", "websocket", "billet.attach.v1", false},
		"an upgrade to another":        {"Upgrade", "h2c", "billet.attach.v1", false},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		r.Header.Set("Connection", tc.connection)
		r.Header.Set("Upgrade", tc.upgrade)

		if tc.protocol != "" {
			r.Header.Set("Sec-WebSocket-Protocol", tc.protocol)
		}

		if got := websocket.Offers(r, "billet.attach.v1"); got != tc.offers {
			t.Errorf("%s: offers %t, want %t", name, got, tc.offers)
		}
	}
}
