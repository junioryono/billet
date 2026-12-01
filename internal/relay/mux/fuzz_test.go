package mux

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// seedFrames are frames as a well-behaved opener writes them.
func seedFrames() [][]byte {
	frameOf := func(kind byte, id uint32, payload []byte) []byte {
		head := make([]byte, headerSize, headerSize+len(payload))
		head[0] = kind
		binary.BigEndian.PutUint32(head[1:], id)
		binary.BigEndian.PutUint32(head[5:], uint32(len(payload)))

		return append(head, payload...)
	}

	return [][]byte{
		frameOf(typeOpen, 1, []byte(`{"kind":"workspace-port","compute":"0123456789abcdef0123456789abcdef","port":3000}`)),
		frameOf(typeData, 1, []byte("GET / HTTP/1.1\r\nHost: p3000-x.previews.example\r\n\r\n")),
		frameOf(typeWindow, 1, []byte{0, 0, 128, 0}),
		frameOf(typeClose, 1, nil),
		frameOf(typeReset, 1, []byte{ResetLost}),
		frameOf(typePing, 0, []byte{0, 0, 0, 0, 0, 0, 0, 1}),
		frameOf(typeRefuse, 2, refusalPayload(&Refusal{Code: "not_permitted", Reason: "no"})),
	}
}

// A FRAME IS EITHER REFUSED OR HELD TO ITS BOUNDS: whatever the bytes, readFrame
// answers a known type and a payload no longer than that type may carry.
func FuzzReadFrame(f *testing.F) {
	for _, s := range seedFrames() {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		fr, err := readFrame(bytes.NewReader(raw))
		if err != nil {
			return
		}

		if fr.kind < typeOpen || fr.kind > typePong {
			t.Fatalf("a frame of type %d was read", fr.kind)
		}

		bound := MaxPayload
		if fr.kind == typeOpen {
			bound = MaxOpen
		}

		if len(fr.payload) > bound {
			t.Fatalf("a payload of %d bytes was read past its bound of %d", len(fr.payload), bound)
		}
	})
}

// WHATEVER A PEER SENDS, the accepting side neither panics nor hangs: it serves what is
// well formed and ends the session on what is not, and every handler it started is
// joined once the session ends.
func FuzzAcceptAPeer(f *testing.F) {
	var all []byte
	for _, s := range seedFrames() {
		f.Add(s)
		all = append(all, s...)
	}

	f.Add(all)

	f.Fuzz(func(t *testing.T, raw []byte) {
		a, b := net.Pipe()
		s := Accept(t.Context(), b, Options{}, func(context.Context, []byte) (io.ReadWriteCloser, error) {
			return echo(), nil
		})

		go func() { ignore(io.Copy(io.Discard, a)) }()

		ignore(a.Write(raw))
		_ = a.Close()

		select {
		case <-s.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the session did not end after its peer went")
		}

		s.Wait()

		// A FULL CONTROL QUEUE ENDS THE SESSION AS DEAD, by design: a peer that floods it is
		// one the session gives up on.
		if err := s.Err(); err != nil && !errors.Is(err, ErrClosed) && !errors.Is(err, ErrProtocol) &&
			!errors.Is(err, ErrDead) {
			t.Fatalf("the session ended with %v", err)
		}
	})
}
