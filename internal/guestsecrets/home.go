package guestsecrets

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// A HOME IS THE RECEIVER'S SECOND EXCHANGE (#513, ADR-017): its owner's credential home,
// whose document carries the key that mounts it, handed over the same root-only vsock
// port as a set, after the fork is recorded proved unique and released and before the
// guest is told its checkout. The receiver mounts it and answers whether it did, so the
// node knows a workspace never starts without its home. One exchange is one home:
// "home <length>" and its document, answered "mounted" or "refused <reason>".

// The frames an exchange begins with.
const (
	frameSet   = "set"
	frameHome  = "home"
	frameToken = "token"
)

// maxHomeFrame bounds a home's document: a few hundred bytes of a subvolume, its
// monitors and its key.
const maxHomeFrame = 16 << 10

// HomeOutcome is what a receiver answered a home.
type HomeOutcome string

const (
	// Mounted is a home the guest now has mounted with its agents' directories made, or
	// had already.
	Mounted HomeOutcome = "mounted"
	// HomeRefused is a home the guest did not mount.
	HomeRefused HomeOutcome = "refused"
)

// The reasons a receiver refuses a home, a closed set.
const (
	// HomeReasonMalformed is an exchange the receiver could not read as one home.
	HomeReasonMalformed = "malformed"
	// HomeReasonRules is a document the guest's rules refuse.
	HomeReasonRules = "rules"
	// HomeReasonMount is a home the guest could not mount, or whose directories it
	// could not make.
	HomeReasonMount = "mount"
	// HomeReasonUnsupported is a guest that mounts no home.
	HomeReasonUnsupported = "unsupported"
)

var homeReasons = map[string]bool{
	HomeReasonMalformed: true, HomeReasonRules: true, HomeReasonMount: true, HomeReasonUnsupported: true,
}

// HomeAnswer is a receiver's answer to one home.
type HomeAnswer struct {
	Outcome HomeOutcome
	// Reason is a refusal's, one of the closed set.
	Reason string
}

func (a HomeAnswer) line() string {
	if a.Outcome == Mounted {
		return string(Mounted) + "\n"
	}

	return string(HomeRefused) + " " + a.Reason + "\n"
}

// parseHomeAnswer reads a receiver's line, refusing anything but one of its answers.
func parseHomeAnswer(line string) (HomeAnswer, error) {
	if line == string(Mounted) {
		return HomeAnswer{Outcome: Mounted}, nil
	}

	if reason, ok := strings.CutPrefix(line, string(HomeRefused)+" "); ok && homeReasons[reason] {
		return HomeAnswer{Outcome: HomeRefused, Reason: reason}, nil
	}

	return HomeAnswer{}, fmt.Errorf("%w: it answered something else", ErrUnanswered)
}

// PushHome hands a home's document to the receiver at the far end of stream and reads
// its answer: the node's half. Any error is ErrUnanswered or a stream's own, and says
// the guest may or may not have the home mounted; a HomeAnswer is the receiver's word.
func PushHome(ctx context.Context, stream io.ReadWriter, document []byte) (HomeAnswer, error) {
	if len(document) == 0 || len(document) > maxHomeFrame {
		return HomeAnswer{}, fmt.Errorf("guestsecrets: a home's document of %d bytes, past the %d a receiver reads",
			len(document), maxHomeFrame)
	}

	frame := make([]byte, 0, len(document)+16)
	frame = append(frame, frameHome+" "+strconv.Itoa(len(document))+"\n"...)
	frame = append(frame, document...)

	defer clear(frame)

	deadline := time.Now().Add(ExchangeBound)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}

	if d, ok := stream.(deadliner); ok {
		if err := d.SetDeadline(deadline); err != nil {
			return HomeAnswer{}, fmt.Errorf("guestsecrets: bound the exchange: %w", err)
		}
	}

	if _, err := stream.Write(frame); err != nil {
		return HomeAnswer{}, fmt.Errorf("%w: write the home: %w", ErrUnanswered, err)
	}

	line, err := readLine(bufio.NewReaderSize(stream, maxLine+1))
	if err != nil {
		return HomeAnswer{}, fmt.Errorf("%w: %w", ErrUnanswered, err)
	}

	return parseHomeAnswer(line)
}

// receiveHome reads a home's document, its header already read, and writes mount's
// answer: refused as malformed when the frame cannot be read, and as unsupported when
// this guest mounts none. The document is cleared once mount has it.
func receiveHome(stream io.Writer, r *bufio.Reader, header string, mount func([]byte) HomeAnswer) error {
	document, err := readBody(r, header, frameHome, maxHomeFrame)

	var answer HomeAnswer

	switch {
	case err != nil:
		answer = HomeAnswer{Outcome: HomeRefused, Reason: HomeReasonMalformed}
	case mount == nil:
		answer = HomeAnswer{Outcome: HomeRefused, Reason: HomeReasonUnsupported}
	default:
		answer = mount(document)
	}

	clear(document)

	// AN ANSWER OUTSIDE THE CLOSED SET IS NEVER WRITTEN: it is the mount's own failure.
	if answer.Outcome != Mounted && !homeReasons[answer.Reason] {
		answer = HomeAnswer{Outcome: HomeRefused, Reason: HomeReasonMount}
	}

	if _, werr := io.WriteString(stream, answer.line()); werr != nil {
		return errors.Join(err, fmt.Errorf("guestsecrets: answer the exchange: %w", werr))
	}

	return err
}
