// Package guesthold is the hold a golden's guest waits at for its capture, and the
// barrier and release a restored fork waits for (ADR-017): `billet guest hold`, run by
// the guest's agent before it reads anything per-lease, and the node's half that asks.
//
// THE PROTOCOL IS LINES ON VSOCK, which a node reaches through the VMM's own socket and
// nothing on any network can. The guest answers every connection "held"; the node,
// holding a capture, reads that and pauses the guest. A restore of the golden reads it
// again from the fork and writes "unique" and its own time; the fork, still held, makes
// itself unique (#938) and answers "unique" and the digests of its new identity, or
// "not-unique" and why; only then does the node write "release" and read "released",
// and the agent goes on to read the fork's own metadata. A connection the snapshot cut
// is the guest back at accept, so a fork always answers a new one.
//
// NO FORK IS RELEASED UNPROVED: a guest told "release" before it proved itself unique
// stays held, so a node that never asks, an older one among them, never runs a fork
// that holds the golden's identity. A golden running a service the guest cannot
// classify answers "unfit" instead of "held", and is never captured.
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
	"strconv"
	"strings"
	"sync"
	"time"
)

// Port is the vsock port the guest's hold listens on, beside the terminal's 5151.
const Port = 5152

// The words of the protocol, each one line, the first word of it where it carries more.
const (
	Held      = "held"
	Release   = "release"
	Released  = "released"
	Unique    = "unique"
	NotUnique = "not-unique"
	Unfit     = "unfit"
)

// Why a guest is not unique, or cannot be a golden: a closed set, so a node names one
// without quoting the guest.
const (
	// RefusedReseed: the kernel's reseed from the VMGenID notification was not seen.
	RefusedReseed = "reseed"
	// RefusedClock: the clock could not be made current against the node's time.
	RefusedClock = "clock"
	// RefusedIdentity: a per-fork identity could not be regenerated, or came back the
	// golden's.
	RefusedIdentity = "identity"
	// RefusedServices: a service is running that the guest cannot classify as clone-safe
	// or reinitialise, or one that it reinitialises did not come back.
	RefusedServices = "services"
	// RefusedUnsupported: the guest's platform cannot make a fork unique at all.
	RefusedUnsupported = "unsupported"
)

// refusals is the closed set a node reads.
var refusals = map[string]bool{
	RefusedReseed: true, RefusedClock: true, RefusedIdentity: true, RefusedServices: true,
	RefusedUnsupported: true,
}

// maxLine bounds a line either end reads: the other end is not trusted to stop. A
// fork's proof is its longest, a word and four digests.
const maxLine = 128

// digestLen is the length of each identity digest, in lowercase hexadecimal.
const digestLen = 16

var (
	// ErrNotHeld is a guest that answered with anything but the word expected.
	ErrNotHeld = errors.New("the guest did not answer as a guest at its hold")
	// ErrNotUnique is a fork that said it could not make itself unique. It is final: the
	// fork stays held, and is never released.
	ErrNotUnique = errors.New("the fork could not make itself unique")
	// ErrUnfit is a golden build that said it runs what no fork of it could be made
	// unique from. It is final: it is never captured.
	ErrUnfit = errors.New("the guest cannot be a golden")
	// ErrReleasedUnproved is a fork asked to prove itself that was already released,
	// which this node never did before reading a proof. It is final.
	ErrReleasedUnproved = errors.New("the fork was released before it proved itself unique")
)

// RefusalError is a final answer from a guest, with the closed reason it gave.
type RefusalError struct {
	err    error
	Reason string
}

func (e *RefusalError) Error() string { return fmt.Sprintf("%s (%s)", e.err, e.Reason) }

func (e *RefusalError) Unwrap() error { return e.err }

// Final reports whether err is an answer that asking again cannot change.
func Final(err error) bool {
	return errors.Is(err, ErrNotUnique) || errors.Is(err, ErrUnfit) || errors.Is(err, ErrReleasedUnproved)
}

// Identity is what a fork proved it holds of its own: the first 16 hexadecimal digits
// of the sha256 of its machine id, its SSH host keys, its hostname and its Docker
// engine's identity. Each differs from the golden's, which the guest checked; a node
// tells forks apart by them.
type Identity struct {
	MachineID, HostKeys, Hostname, Docker string
}

// String is the identity as it is written after "unique".
func (id Identity) String() string {
	return id.MachineID + " " + id.HostKeys + " " + id.Hostname + " " + id.Docker
}

// ParseIdentity reads an identity as String writes it, refusing anything else.
func ParseIdentity(s string) (Identity, error) {
	fields := strings.Split(s, " ")
	if len(fields) != 4 {
		return Identity{}, errors.New("guesthold: an identity is four digests")
	}

	for _, f := range fields {
		if !isDigest(f) {
			return Identity{}, errors.New("guesthold: an identity's digest is 16 lowercase hexadecimal digits")
		}
	}

	return Identity{MachineID: fields[0], HostKeys: fields[1], Hostname: fields[2], Docker: fields[3]}, nil
}

func isDigest(s string) bool {
	if len(s) != digestLen {
		return false
	}

	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// refusalOf is a final answer's reason, one of the closed set, or "unknown".
func refusalOf(err error, reason string) error {
	if !refusals[reason] {
		reason = "unknown"
	}

	return &RefusalError{err: err, Reason: reason}
}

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

// AwaitHeld reads a guest's "held" from stream: the guest is at its hold. A guest that
// answers "unfit" is refused for good (ErrUnfit).
func AwaitHeld(stream io.Reader) error {
	first, err := ReadLine(bufio.NewReader(stream))
	if err != nil {
		return fmt.Errorf("guesthold: read %q: %w", Held, err)
	}

	if word, reason, _ := strings.Cut(first, " "); word == Unfit {
		return refusalOf(ErrUnfit, reason)
	}

	if first != Held {
		// NEVER QUOTED: the line is the guest's.
		return fmt.Errorf("%w: expected %q", ErrNotHeld, Held)
	}

	return nil
}

// ProveUnique asks a fork held at its hold to make itself unique against now, the
// node's time read just before it is written, and answers the identity it proved. A
// fork that says it cannot is refused for good (ErrNotUnique), and so is one already
// released (ErrReleasedUnproved), which no node did before reading a proof; anything
// else unreadable is asked again by the caller, since it proves nothing either way.
func ProveUnique(stream io.ReadWriter, now func() time.Time) (Identity, error) {
	r := bufio.NewReader(stream)

	first, err := ReadLine(r)
	if err != nil {
		return Identity{}, fmt.Errorf("guesthold: read %q: %w", Held, err)
	}

	switch word, reason, _ := strings.Cut(first, " "); {
	case first == Released:
		return Identity{}, ErrReleasedUnproved
	case word == Unfit:
		return Identity{}, refusalOf(ErrUnfit, reason)
	case first != Held:
		return Identity{}, fmt.Errorf("%w: expected %q", ErrNotHeld, Held)
	}

	if _, err := io.WriteString(stream, Unique+" "+strconv.FormatInt(now().UnixNano(), 10)+"\n"); err != nil {
		return Identity{}, fmt.Errorf("guesthold: write %q: %w", Unique, err)
	}

	answer, err := ReadLine(r)
	if err != nil {
		return Identity{}, fmt.Errorf("guesthold: read the fork's proof: %w", err)
	}

	word, rest, _ := strings.Cut(answer, " ")

	switch word {
	case Unique:
		id, err := ParseIdentity(rest)
		if err != nil {
			return Identity{}, fmt.Errorf("%w: %w", ErrNotHeld, err)
		}

		return id, nil
	case NotUnique:
		return Identity{}, refusalOf(ErrNotUnique, rest)
	default:
		// NEVER QUOTED: the line is the guest's.
		return Identity{}, fmt.Errorf("%w: expected %q or %q", ErrNotHeld, Unique, NotUnique)
	}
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

// nodeTime reads the node's time as "unique" carries it, in nanoseconds since the epoch.
func nodeTime(s string) (time.Time, bool) {
	ns, err := strconv.ParseInt(s, 10, 64)
	if err != nil || ns <= 0 {
		return time.Time{}, false
	}

	return time.Unix(0, ns), true
}

// Fork is what a guest at its hold knows of being made unique: whether it could be a
// golden at all, and the barrier that makes a fork of it unique, run once, the first
// time a node asks, and answered the same every time after.
type Fork struct {
	// Unfit, asked on every connection, says why this guest cannot be a golden, one of
	// the closed set, or nothing: an unfit guest answers "unfit" rather than "held", and
	// is never captured or released. Asked each time, so what runs when a node asks is
	// what is judged. Nil is a guest with nothing to judge.
	Unfit func() string
	// Prove makes the fork unique against the node's time, received at the instant
	// given, and answers its identity, or why it could not.
	Prove func(host time.Time, received time.Time) (Identity, string)

	mu      sync.Mutex
	asked   bool
	id      Identity
	refusal string
}

// prove runs the barrier the first time it is asked, and answers what that run did
// every time.
func (f *Fork) prove(host, received time.Time) (Identity, string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if !f.asked {
		f.asked = true
		f.id, f.refusal = f.Prove(host, received)
	}

	return f.id, f.refusal
}

// proven reports whether the barrier ran and passed.
func (f *Fork) proven() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.asked && f.refusal == ""
}

// Answer is the guest's half of one connection: it writes "held" (or "unfit"), then
// reads one line. "unique" and a time runs the barrier and answers its proof, and the
// guest stays held; "release" releases it, after writing "released", only once it has
// proved itself unique. Anything else, or a connection cut, leaves the guest held.
func Answer(stream io.ReadWriter, fork *Fork) (bool, error) {
	if fork.Unfit != nil {
		if why := fork.Unfit(); why != "" {
			if _, err := io.WriteString(stream, Unfit+" "+why+"\n"); err != nil {
				return false, fmt.Errorf("guesthold: write %q: %w", Unfit, err)
			}

			return false, nil
		}
	}

	if _, err := io.WriteString(stream, Held+"\n"); err != nil {
		return false, fmt.Errorf("guesthold: write %q: %w", Held, err)
	}

	got, err := ReadLine(bufio.NewReader(stream))
	if err != nil {
		return false, err
	}

	received := time.Now()

	word, rest, _ := strings.Cut(got, " ")

	switch {
	case word == Unique:
		// A TIME THAT IS NOT ONE proves nothing and is not answered: the guest stays held.
		host, ok := nodeTime(rest)
		if !ok {
			return false, nil
		}

		id, refusal := fork.prove(host, received)

		answer := Unique + " " + id.String()
		if refusal != "" {
			answer = NotUnique + " " + refusal
		}

		if _, err := io.WriteString(stream, answer+"\n"); err != nil {
			return false, fmt.Errorf("guesthold: write the proof: %w", err)
		}

		return false, nil
	case got == Release && fork.proven():
		if _, err := io.WriteString(stream, Released+"\n"); err != nil {
			return false, fmt.Errorf("guesthold: write %q: %w", Released, err)
		}

		return true, nil
	default:
		// A RELEASE BEFORE A PROOF, or any other word: still held.
		return false, nil
	}
}
