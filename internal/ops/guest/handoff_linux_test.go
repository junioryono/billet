//go:build linux

package guest

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guesthold"
)

// releasedChildEnv makes TestHoldReleasedChild the child a hand-off starts.
const releasedChildEnv = "BILLET_GUEST_HOLD_RELEASED_CHILD"

// A RELEASE IS ANSWERED AFTER THE HOLD THAT GAVE IT HAS GONE: the listener is handed to
// a child of its own session as fd 3, the parent lets it go, and a node asking again
// hears "released" from the child. A Unix socket stands in for vsock: the child serves
// whatever listening socket it was handed.
func TestAReleaseIsAnsweredAfterTheHoldHasGone(t *testing.T) {
	t.Parallel()

	sock := filepath.Join(t.TempDir(), "hold.sock")

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}

	unixLn, ok := ln.(*net.UnixListener)
	if !ok {
		t.Fatalf("a unix listener is a %T", ln)
	}

	unixLn.SetUnlinkOnClose(false)

	listener, err := unixLn.File()
	if err != nil {
		t.Fatal(err)
	}

	if err := startReleased(t.Context(), listener, os.Args[0], []string{"-test.run=^TestHoldReleasedChild$"},
		append(os.Environ(), releasedChildEnv+"=1")); err != nil {
		t.Fatalf("hand the release off: %v", err)
	}

	// THE PARENT LETS GO OF EVERY COPY: only the child holds the listener now.
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(10 * time.Second)

	for {
		answer, err := askOnce(t.Context(), sock)
		if err == nil && answer == guesthold.Released {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("the handed-off listener answered %q (%v), want %q", answer, err, guesthold.Released)
		}

		time.Sleep(50 * time.Millisecond)
	}
}

// askOnce connects to sock and reads one line.
func askOnce(ctx context.Context, sock string) (string, error) {
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", sock)
	if err != nil {
		return "", err
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return "", err
	}

	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(line), nil
}

// TestHoldReleasedChild is the child a hand-off starts: it serves its fd 3 as `billet
// guest hold-released` does, for a few seconds, and exits.
func TestHoldReleasedChild(t *testing.T) {
	if os.Getenv(releasedChildEnv) != "1" {
		t.Skip("the child of TestAReleaseIsAnsweredAfterTheHoldHasGone")
	}

	env, _, _ := testEnv()

	err := serveReleased(t.Context(), env, 3, 5*time.Second)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("serveReleased: %v", err)
	}
}
