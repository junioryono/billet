//go:build linux

package firecracker

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/junioryono/billet/internal/provider"
)

// vmmEnd is a unix socket pair whose far end the test answers as a VMM would. A real socket,
// because the peer's uid is the thing being checked.
func vmmEnd(t *testing.T) (*net.UnixConn, net.Conn) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "v.sock")

	var listen net.ListenConfig

	ln, err := listen.Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var dialer net.Dialer

	near, err := dialer.DialContext(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { near.Close() })

	far, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { far.Close() })

	unix, ok := near.(*net.UnixConn)
	if !ok {
		t.Fatalf("a unix dial gave %T", near)
	}

	return unix, far
}

// THE VMM'S ANSWER DECIDES: `OK <port>` is a stream, with whatever followed it in the same read
// still there, and anything else is nothing listening, never quoted.
func TestAVsockHandshakeReadsTheVMMsAnswer(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("uid 0 is refused as a microVM's, so this needs another account")
	}

	near, far := vmmEnd(t)

	done := make(chan error, 1)
	go func() {
		line := make([]byte, 64)

		n, err := far.Read(line)
		if err == nil && string(line[:n]) != "CONNECT 5151\n" {
			err = errors.New("asked " + string(line[:n]))
		}

		if err == nil {
			_, err = far.Write([]byte("OK 1073741824\nfirst bytes"))
		}

		done <- err
	}()

	stream, err := handshakeVsock(t.Context(), near, os.Geteuid(), 5151)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the VMM's side: %v", err)
	}

	got := make([]byte, len("first bytes"))
	if _, err := io.ReadFull(stream, got); err != nil || string(got) != "first bytes" {
		t.Errorf("after the answer the stream read %q, %v", got, err)
	}

	// A HALF-CLOSE REACHES THE VMM'S END as the end of what it reads, through the wrapper
	// the handshake answers, which a relay passes a peer's half-close on through (#511).
	half, ok := stream.(interface{ CloseWrite() error })
	if !ok {
		t.Fatalf("the stream %T offers no half-close", stream)
	}

	if err := half.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}

	// BOUNDED, so a half-close that never arrives fails here rather than at the package's
	// timeout.
	deadline := time.Now().Add(10 * time.Second)
	if err := far.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}

	if rest, err := io.ReadAll(far); err != nil || len(rest) != 0 {
		t.Errorf("after a half-close the VMM's end read %q, %v; want the end of the stream", rest, err)
	}

	if _, err := far.Write([]byte("an answer after the end")); err != nil {
		t.Fatalf("the VMM's end could not answer after a half-close: %v", err)
	}

	conn, ok := stream.(net.Conn)
	if !ok {
		t.Fatalf("the stream %T is not a connection", stream)
	}

	if err := conn.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}

	back := make([]byte, len("an answer after the end"))
	if _, err := io.ReadFull(stream, back); err != nil || string(back) != "an answer after the end" {
		t.Errorf("after a half-close the answer read %q, %v", back, err)
	}
}

// A SOCKET ANSWERED BY ANOTHER UID IS NOT THIS MICROVM'S, however it answers: a VMM that has been
// taken over can link its socket to another lease's.
func TestAVsockAnsweredByAnotherUIDIsRefused(t *testing.T) {
	t.Parallel()

	near, _ := vmmEnd(t)

	_, err := handshakeVsock(t.Context(), near, os.Geteuid()+1, 5151)
	if !errors.Is(err, errVMMPeer) {
		t.Errorf("another uid's socket: %v", err)
	}

	near2, _ := vmmEnd(t)

	if _, err := handshakeVsock(t.Context(), near2, 0, 5151); !errors.Is(err, errVMMPeer) {
		t.Errorf("a resource record naming no uid: %v", err)
	}
}

// NOTHING LISTENING IS ITS OWN ANSWER, and what a VMM said is never in the error.
func TestAVsockWithNothingListeningSaysSo(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("uid 0 is refused as a microVM's, so this needs another account")
	}

	for name, tc := range map[string]struct {
		answer string
		want   error
	}{
		// ONLY A CLOSE BEFORE ANY ANSWER SAYS NOTHING LISTENS; anything else unreadable is
		// could-not-tell.
		"closed":         {"", provider.ErrNoGuestListener},
		"another":        {"HOSTILE words\n", errVsockUnreadable},
		"past bound":     {strings.Repeat("HOSTILE", 20), errVsockUnreadable},
		"no line end":    {"HOSTILE", errVsockUnreadable},
		"OK and words":   {"OK HOSTILE\n", errVsockUnreadable},
		"OK and no port": {"OK \n", errVsockUnreadable},
	} {
		answer := tc.answer
		near, far := vmmEnd(t)

		go func() {
			_, _ = far.Read(make([]byte, 64)) //nolint:errcheck // the handshake's answer is what is checked
			_, _ = far.Write([]byte(answer))  //nolint:errcheck // the handshake's answer is what is checked
			_ = far.Close()
		}()

		_, err := handshakeVsock(t.Context(), near, os.Geteuid(), 5151)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}

		if err != nil && strings.Contains(err.Error(), "HOSTILE") {
			t.Errorf("%s: the error quotes the VMM: %v", name, err)
		}
	}
}

// A READ THAT FAILED IS NOT AN ANSWER: a VMM that stalled says nothing of whether the guest listens,
// and the node must not say it does not.
func TestAVsockThatStalledIsNotNothingListening(t *testing.T) {
	t.Parallel()

	_, err := readVsockAnswer(bufio.NewReader(iotest.ErrReader(os.ErrDeadlineExceeded)))
	if err == nil || errors.Is(err, provider.ErrNoGuestListener) {
		t.Errorf("a read that timed out: %v", err)
	}

	_, err = readVsockAnswer(bufio.NewReader(strings.NewReader("")))
	if !errors.Is(err, provider.ErrNoGuestListener) {
		t.Errorf("a VMM that closed: %v", err)
	}
}

// A HANDSHAKE WHOSE STREAM WAS GIVEN UP ENDS AT ONCE: a VMM that has not answered holds
// neither the socket nor the open's place until its deadline.
func TestAVsockHandshakeEndsWithItsContext(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("uid 0 is refused as a microVM's, so this needs another account")
	}

	near, far := vmmEnd(t)

	asked := make(chan struct{})

	go func() {
		line := make([]byte, 64)
		if _, err := far.Read(line); err == nil {
			close(asked)
		}
	}()

	ctx, cancel := context.WithCancel(t.Context())
	answered := make(chan error, 1)

	go func() {
		_, err := handshakeVsock(ctx, near, os.Geteuid(), 5151)
		answered <- err
	}()

	// THE VMM HAS THE QUESTION AND SAYS NOTHING, so the handshake is waiting on its read.
	select {
	case <-asked:
	case err := <-answered:
		t.Fatalf("the handshake answered %v before the VMM was asked anything", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the VMM was never asked")
	}

	cancel()

	select {
	case err := <-answered:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a handshake given up answered %v, want context.Canceled", err)
		}
	case <-time.After(vsockHandshakeTimeout / 2):
		t.Fatal("a handshake given up waited for the VMM")
	}
}
