//go:build linux

package guest

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guesthold"
)

// releasedChildEnv makes TestHoldReleasedChild the child a hand-off starts, and names
// the directory it writes its pid and its ending into.
const releasedChildEnv = "BILLET_GUEST_HOLD_RELEASED_CHILD"

// releasedChildLinger is how long the test's child serves before it ends.
const releasedChildLinger = 2 * time.Second

// A RELEASE IS ANSWERED AFTER THE HOLD THAT GAVE IT HAS GONE: the listener is handed to
// a child of its own session as fd 3, the parent lets it go, and a node asking again
// hears "released" from the child. A Unix socket stands in for vsock: the child serves
// whatever listening socket it was handed.
func TestAReleaseIsAnsweredAfterTheHoldHasGone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	sock := filepath.Join(dir, "hold.sock")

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
		append(os.Environ(), releasedChildEnv+"="+dir)); err != nil {
		t.Fatalf("hand the release off: %v", err)
	}

	// A CHILD THAT OUTLIVES A FAILED TEST IS ENDED: it was let go, so its pid is what
	// it wrote, and it is signalled only while it has not written its ending.
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(dir, "ended")); err == nil {
			return
		}

		raw, err := os.ReadFile(filepath.Join(dir, "pid"))
		if err != nil {
			return
		}

		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Errorf("end the handed-off child %d: %v", pid, err)
			}
		}
	})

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
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("the handed-off listener answered %q (%v), want %q", answer, err, guesthold.Released)
		}

		time.Sleep(50 * time.Millisecond)
	}

	// AND IT ENDS BY ITSELF, CLEANLY, soon after its linger: a child that failed, or that
	// would serve for ever, fails this test.
	deadline = time.Now().Add(releasedChildLinger + 10*time.Second)

	for {
		ended, err := os.ReadFile(filepath.Join(dir, "ended"))
		if err == nil {
			if got := strings.TrimSpace(string(ended)); got != "ok" {
				t.Fatalf("the handed-off child ended with %q", got)
			}

			return
		}

		if time.Now().After(deadline) {
			t.Fatal("the handed-off child had not ended well past its linger")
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
	dir := os.Getenv(releasedChildEnv)
	if dir == "" {
		t.Skip("the child of TestAReleaseIsAnsweredAfterTheHoldHasGone")
	}

	if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}

	env, _, _ := testEnv()

	ending := "ok"
	if err := serveReleased(t.Context(), env, 3, releasedChildLinger); err != nil &&
		!errors.Is(err, context.DeadlineExceeded) {
		ending = err.Error()
	}

	// WHOLE OR ABSENT, so the parent never reads a marker half written.
	if err := os.WriteFile(filepath.Join(dir, "ended.tmp"), []byte(ending), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(filepath.Join(dir, "ended.tmp"), filepath.Join(dir, "ended")); err != nil {
		t.Fatal(err)
	}
}
