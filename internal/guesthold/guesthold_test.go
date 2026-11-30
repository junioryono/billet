package guesthold

import (
	"bufio"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
)

// THE TWO HALVES SPEAK ONE PROTOCOL: a node's release is the guest's, and leaves the
// guest released.
func TestANodesReleaseReleasesTheGuest(t *testing.T) {
	t.Parallel()

	node, guest := net.Pipe()

	released := make(chan bool, 1)

	go func() {
		defer guest.Close()

		ok, err := Answer(guest)
		if err != nil {
			t.Errorf("Answer: %v", err)
		}

		released <- ok
	}()

	if err := ReleaseHeld(node); err != nil {
		t.Fatalf("ReleaseHeld: %v", err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if !<-released {
		t.Error("the guest was not released by a node's release")
	}
}

// A CAPTURE'S QUESTION LEAVES THE GUEST HELD: it reads "held" and hangs up, and the
// guest is still at its hold for the next connection.
func TestACapturesQuestionLeavesTheGuestHeld(t *testing.T) {
	t.Parallel()

	node, guest := net.Pipe()

	released := make(chan bool, 1)

	go func() {
		defer guest.Close()

		ok, err := Answer(guest)
		released <- ok && err == nil
	}()

	if err := AwaitHeld(node); err != nil {
		t.Fatalf("AwaitHeld: %v", err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if <-released {
		t.Error("a capture's question released the guest")
	}
}

// ANY OTHER WORD IS NOT A GUEST AT ITS HOLD, and is never quoted back; a line with no
// end is refused once it is longer than any word.
func TestAnythingButTheWordIsRefusedUnquoted(t *testing.T) {
	t.Parallel()

	for _, answer := range []string{"HELD\n", "held \n", "release\n", "secret-token-1234\n"} {
		if err := AwaitHeld(strings.NewReader(answer)); !errors.Is(err, ErrNotHeld) {
			t.Errorf("AwaitHeld(%q) = %v, want ErrNotHeld", answer, err)
		}
	}

	if err := AwaitHeld(strings.NewReader("secret-token-1234\n")); strings.Contains(err.Error(), "secret") {
		t.Errorf("a refusal quoted what the guest wrote: %v", err)
	}

	if _, err := ReadLine(bufio.NewReader(strings.NewReader(strings.Repeat("h", 200)))); err == nil {
		t.Error("ReadLine accepted a line longer than any word")
	}

	if err := AwaitHeld(strings.NewReader("hel")); !errors.Is(err, io.EOF) {
		t.Errorf("AwaitHeld of a cut line = %v, want EOF", err)
	}
}

// A GUEST TOLD ANYTHING BUT "release" STAYS HELD.
func TestAGuestToldAnythingElseStaysHeld(t *testing.T) {
	t.Parallel()

	for _, said := range []string{"releasE\n", "release now\n", "\n"} {
		node, guest := net.Pipe()

		released := make(chan bool, 1)

		go func() {
			defer guest.Close()

			ok, err := Answer(guest)
			released <- ok && err == nil
		}()

		r := bufio.NewReader(node)
		if err := Expect(r, Held); err != nil {
			t.Fatal(err)
		}

		if _, err := io.WriteString(node, said); err != nil {
			t.Fatal(err)
		}

		if <-released {
			t.Errorf("a guest told %q was released", said)
		}

		if err := node.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A FORK ALREADY RELEASED IS RELEASED: its "released" at once is the answer, and it is
// told nothing more.
func TestAForkAlreadyReleasedIsReleased(t *testing.T) {
	t.Parallel()

	node, guest := net.Pipe()

	told := make(chan string, 1)

	go func() {
		defer guest.Close()

		if err := AnswerReleased(guest); err != nil {
			t.Errorf("AnswerReleased: %v", err)
		}

		rest, err := io.ReadAll(guest)
		if err != nil {
			rest = []byte("unreadable: " + err.Error())
		}

		told <- string(rest)
	}()

	if err := ReleaseHeld(node); err != nil {
		t.Fatalf("ReleaseHeld of a released fork: %v", err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if rest := <-told; rest != "" {
		t.Errorf("a released fork was told %q", rest)
	}

	if err := ReleaseHeld(struct {
		io.Reader
		io.Writer
	}{strings.NewReader("busy\n"), io.Discard}); !errors.Is(err, ErrNotHeld) {
		t.Errorf("ReleaseHeld of a stranger = %v, want ErrNotHeld", err)
	}
}
