// Package guesthold is the hold a golden's guest waits at for its capture, and the
// release a restored fork waits for (ADR-017): `billet guest hold`, run by the guest's
// agent before it reads anything per-lease, and the node's half that asks.
//
// THE PROTOCOL IS THREE LINES ON VSOCK, which a node reaches through the VMM's own
// socket and nothing on any network can. The guest answers every connection "held";
// the node, holding a capture, reads that and pauses the guest; a restore of the golden
// reads it again from the fork, writes "release" and reads "released", and the agent
// goes on to read the fork's own metadata. A connection the snapshot cut is the guest
// back at accept, so a fork always answers a new one.
//
// A RELEASE IS ANSWERED POSITIVELY, EVEN WHEN ITS ANSWER IS LOST. Once released, the
// guest hands its listener to a process of its own that answers every connection
// "released" for a while (ServeReleased), so a node that missed the first "released"
// asks again and hears it, and never has to read a guest that stopped listening as one
// that was released.
//
// WHAT THE GUEST SAYS DECIDES NOTHING BUT ITSELF. A guest that answers "held" when it
// is not is a golden that holds what it ran, which is why only a trusted guest is
// captured; a node never acts on any other word, and never quotes one.
//
// A leaf: the standard library, and x/sys/unix for the guest's listener.
package guesthold

import (
	"bufio"
	"errors"
	"fmt"
	"io"
)

// Port is the vsock port the guest's hold listens on, beside the terminal's 5151.
const Port = 5152

// The words of the protocol, each one line.
const (
	Held     = "held"
	Release  = "release"
	Released = "released"
)

// maxLine bounds a line either end reads: the other end is not trusted to stop.
const maxLine = 64

// ErrNotHeld is a guest that answered with anything but the word expected.
var ErrNotHeld = errors.New("the guest did not answer as a guest at its hold")

// ReadLine reads one line of at most maxLine bytes, without its newline.
func ReadLine(r *bufio.Reader) (string, error) {
	var line []byte

	for len(line) <= maxLine {
		b, err := r.ReadByte()
		if err != nil {
			return "", err
		}

		if b == '\n' {
			return string(line), nil
		}

		line = append(line, b)
	}

	return "", fmt.Errorf("guesthold: a line longer than %d bytes", maxLine)
}

// Expect reads one line and refuses it unless it is want.
func Expect(r *bufio.Reader, want string) error {
	got, err := ReadLine(r)
	if err != nil {
		return fmt.Errorf("guesthold: read %q: %w", want, err)
	}

	if got != want {
		// NEVER QUOTED: the line is the guest's.
		return fmt.Errorf("%w: expected %q", ErrNotHeld, want)
	}

	return nil
}

// AwaitHeld reads a guest's "held" from stream: the guest is at its hold.
func AwaitHeld(stream io.Reader) error {
	return Expect(bufio.NewReader(stream), Held)
}

// ReleaseHeld releases a fork from its hold: a fork already released answers
// "released" at once; one still held answers "held", is written "release" and answers
// "released". Anything else is not a fork at its hold.
func ReleaseHeld(stream io.ReadWriter) error {
	r := bufio.NewReader(stream)

	first, err := ReadLine(r)
	if err != nil {
		return fmt.Errorf("guesthold: read %q: %w", Held, err)
	}

	if first == Released {
		return nil
	}

	if first != Held {
		// NEVER QUOTED: the line is the guest's.
		return fmt.Errorf("%w: expected %q or %q", ErrNotHeld, Held, Released)
	}

	if _, err := io.WriteString(stream, Release+"\n"); err != nil {
		return fmt.Errorf("guesthold: write %q: %w", Release, err)
	}

	return Expect(r, Released)
}

// AnswerReleased is a released guest's half of one connection: "released", and nothing
// it is told changes that.
func AnswerReleased(stream io.Writer) error {
	if _, err := io.WriteString(stream, Released+"\n"); err != nil {
		return fmt.Errorf("guesthold: write %q: %w", Released, err)
	}

	return nil
}

// Answer is the guest's half of one connection: it writes "held", then reads one line,
// and answers whether that was "release", after writing "released" for it. Anything
// else, or a connection cut, leaves the guest held.
func Answer(stream io.ReadWriter) (bool, error) {
	if _, err := io.WriteString(stream, Held+"\n"); err != nil {
		return false, fmt.Errorf("guesthold: write %q: %w", Held, err)
	}

	got, err := ReadLine(bufio.NewReader(stream))
	if err != nil {
		return false, err
	}

	if got != Release {
		return false, nil
	}

	if _, err := io.WriteString(stream, Released+"\n"); err != nil {
		return false, fmt.Errorf("guesthold: write %q: %w", Released, err)
	}

	return true, nil
}
