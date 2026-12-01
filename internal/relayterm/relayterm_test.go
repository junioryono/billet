package relayterm

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/relay"
)

// sessionPipe runs a session against a guest the test plays, and answers the guest's end and how
// the session ended.
func sessionPipe(t *testing.T, in io.Reader, resizes <-chan [2]uint16) (net.Conn, *bytes.Buffer, <-chan sessionEnd) {
	t.Helper()

	operator, guest := net.Pipe()
	t.Cleanup(func() {
		operator.Close()
		guest.Close()
	})

	if err := guest.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer

	done := make(chan sessionEnd, 1)

	go func() {
		status, err := Session(operator, in, &out, resizes)
		done <- sessionEnd{status, err}
	}()

	return guest, &out, done
}

type sessionEnd struct {
	status int
	err    error
}

func awaitSession(t *testing.T, done <-chan sessionEnd) sessionEnd {
	t.Helper()

	select {
	case end := <-done:
		return end
	case <-time.After(30 * time.Second):
		t.Fatal("the session did not end")

		return sessionEnd{}
	}
}

// A SESSION CARRIES BOTH WAYS AND ANSWERS THE SHELL'S STATUS: what is typed goes out as data, a
// window as a resize, what comes back to the terminal, and the exit frame ends it.
func TestASessionCarriesBothWaysAndEndsWithTheShell(t *testing.T) {
	t.Parallel()

	inner, typing := io.Pipe()
	defer typing.Close()

	resizes := make(chan [2]uint16, 1)
	resizes <- [2]uint16{24, 80}

	guest, out, done := sessionPipe(t, inner, resizes)

	frame, err := relay.ReadFrame(guest)
	if err != nil || frame.Kind != relay.KindResize {
		t.Fatalf("the first frame was %+v, %v; want the window", frame, err)
	}

	rows, cols, err := relay.ParseResize(frame.Payload)
	if err != nil || rows != 24 || cols != 80 {
		t.Errorf("the window read %d by %d, %v", rows, cols, err)
	}

	go func() { _, _ = typing.Write([]byte("ls\n")) }() //nolint:errcheck // the read at the other end is what is checked

	frame, err = relay.ReadFrame(guest)
	if err != nil || frame.Kind != relay.KindData || string(frame.Payload) != "ls\n" {
		t.Fatalf("what was typed arrived as %+v, %v", frame, err)
	}

	if err := relay.WriteFrame(guest, relay.KindData, []byte("a file\n")); err != nil {
		t.Fatal(err)
	}
	if err := relay.WriteFrame(guest, relay.KindExit, relay.ExitPayload(3)); err != nil {
		t.Fatal(err)
	}

	end := awaitSession(t, done)
	if end.err != nil || end.status != 3 {
		t.Errorf("the session ended %+v, want the shell's 3", end)
	}
	if out.String() != "a file\n" {
		t.Errorf("the terminal shows %q", out.String())
	}
}

// A STREAM THAT ENDS WITHOUT A STATUS IS AN ERROR, never zero: a VM destroyed under a session must
// not read as a shell that exited cleanly.
func TestAStreamEndingWithoutAStatusIsAnError(t *testing.T) {
	t.Parallel()

	inner, typing := io.Pipe()
	defer typing.Close()

	guest, _, done := sessionPipe(t, inner, nil)

	if err := guest.Close(); err != nil {
		t.Fatal(err)
	}

	if end := awaitSession(t, done); !errors.Is(end.err, ErrNoStatus) {
		t.Errorf("a stream that ended read as status %d, %v; want ErrNoStatus", end.status, end.err)
	}
}

// A FRAME NO END WRITES ENDS THE SESSION, and quotes nothing of it.
func TestAFrameNoEndWritesEndsTheSession(t *testing.T) {
	t.Parallel()

	inner, typing := io.Pipe()
	defer typing.Close()

	guest, _, done := sessionPipe(t, inner, nil)

	go func() { _, _ = guest.Write([]byte("\x09HOSTILE")) }() //nolint:errcheck // the read at the other end is what is checked

	end := awaitSession(t, done)
	if end.err == nil {
		t.Fatal("a frame of no kind was taken")
	}
	if strings.Contains(end.err.Error(), "HOSTILE") {
		t.Errorf("the error quotes the guest: %v", end.err)
	}
}

// A WINDOW THAT CLOSES SENDS NOTHING MORE: a closed channel of sizes is the
// sender's end, never a stream of empty windows.
func TestAClosedWindowSendsNothing(t *testing.T) {
	t.Parallel()

	inner, typing := io.Pipe()
	defer typing.Close()

	resizes := make(chan [2]uint16)
	close(resizes)
	guest, _, done := sessionPipe(t, inner, resizes)

	if err := guest.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if frame, err := relay.ReadFrame(guest); err == nil {
		t.Fatalf("a closed window sent a frame of kind %d", frame.Kind)
	}

	if err := relay.WriteFrame(guest, relay.KindExit, relay.ExitPayload(0)); err != nil {
		t.Fatal(err)
	}
	if end := awaitSession(t, done); end.err != nil {
		t.Errorf("the session: %v", end.err)
	}
}
