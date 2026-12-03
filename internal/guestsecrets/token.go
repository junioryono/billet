package guestsecrets

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// THE REPOSITORY TOKEN IS THE RECEIVER'S THIRD EXCHANGE (#1191, ADR-043): the token the
// workspace's git pushes with (#1001), handed over the same root-only vsock port as a set,
// once the fork is recorded proved unique and released, and again at every renewal. The
// receiver holds it in its ramfs as the workspace user's file, read-only, which git's
// credential helper (`billet guest repository-token`, run as that user) reads at TokenPath;
// never in the guest's metadata, which every process in the guest and anything that
// reaches its network namespace can read. One exchange is one token: "token <length>" and
// its document, answered "held" or "refused <reason>".
//
// THE DOCUMENT IS OPAQUE HERE: the receiver's handler judges it (agentauth's rules), and
// nothing of it is ever quoted.

// MaxTokenDocument bounds a token's document, as it is pushed, held and read by the
// helper: agentauth's bound on a document it parses, which holds a repository's name, its
// expiry and a token of at most 4096 printable bytes, each of which its encoding writes as
// two at most, with the JSON around them (a test in internal/ops/guest, which reads both,
// holds the two to each other).
const MaxTokenDocument = 16 << 10

// maxTokenFrame is MaxTokenDocument, the frame's own bound.
const maxTokenFrame = MaxTokenDocument

// The token's place in a store: a directory of its own beside the set, exchanged whole
// when the token is replaced, holding the one file.
const (
	tokenDir = "token"
	// TokenFile is the file the token's document is held in, below the store's root.
	TokenFile = "repository-token"
)

// TokenPath is where a store at root holds the repository token's document.
func TokenPath(root string) string { return filepath.Join(root, tokenDir, TokenFile) }

// TokenOutcome is what a receiver answered a token.
type TokenOutcome string

const (
	// Held is a token the guest now holds, in place of the one it held.
	Held TokenOutcome = "held"
	// TokenRefused is a token the guest did not take: refused by its rules or unsupported,
	// its old one kept; or a failure of its store, after which it may hold either, which the
	// node reads as could-not-tell.
	TokenRefused TokenOutcome = "refused"
)

// The reasons a receiver refuses a token, a closed set.
const (
	// TokenReasonMalformed is an exchange the receiver could not read as one token.
	TokenReasonMalformed = "malformed"
	// TokenReasonRules is a document the guest's rules refuse.
	TokenReasonRules = "rules"
	// TokenReasonStore is a token the guest could not write to its ramfs.
	TokenReasonStore = "store"
	// TokenReasonUnsupported is a guest that holds no token.
	TokenReasonUnsupported = "unsupported"
)

var tokenReasons = map[string]bool{
	TokenReasonMalformed: true, TokenReasonRules: true, TokenReasonStore: true, TokenReasonUnsupported: true,
}

// TokenAnswer is a receiver's answer to one token.
type TokenAnswer struct {
	Outcome TokenOutcome
	// Reason is a refusal's, one of the closed set.
	Reason string
}

func (a TokenAnswer) line() string {
	if a.Outcome == Held {
		return string(Held) + "\n"
	}

	return string(TokenRefused) + " " + a.Reason + "\n"
}

// parseTokenAnswer reads a receiver's line, refusing anything but one of its answers.
func parseTokenAnswer(line string) (TokenAnswer, error) {
	if line == string(Held) {
		return TokenAnswer{Outcome: Held}, nil
	}

	if reason, ok := strings.CutPrefix(line, string(TokenRefused)+" "); ok && tokenReasons[reason] {
		return TokenAnswer{Outcome: TokenRefused, Reason: reason}, nil
	}

	return TokenAnswer{}, fmt.Errorf("%w: it answered something else", ErrUnanswered)
}

// PushToken hands a token's document to the receiver at the far end of stream and reads its
// answer: the node's half. Any error is ErrUnanswered or a stream's own, and says the guest
// may or may not hold the token; a TokenAnswer is the receiver's word.
func PushToken(ctx context.Context, stream io.ReadWriter, document []byte) (TokenAnswer, error) {
	if len(document) == 0 || len(document) > maxTokenFrame {
		return TokenAnswer{}, fmt.Errorf("guestsecrets: a token's document of %d bytes, past the %d a receiver reads",
			len(document), maxTokenFrame)
	}

	frame := make([]byte, 0, len(document)+16)
	frame = append(frame, frameToken+" "+strconv.Itoa(len(document))+"\n"...)
	frame = append(frame, document...)

	defer clear(frame)

	deadline := time.Now().Add(ExchangeBound)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}

	if d, ok := stream.(deadliner); ok {
		if err := d.SetDeadline(deadline); err != nil {
			return TokenAnswer{}, fmt.Errorf("guestsecrets: bound the exchange: %w", err)
		}
	}

	if _, err := stream.Write(frame); err != nil {
		return TokenAnswer{}, fmt.Errorf("%w: write the token: %w", ErrUnanswered, err)
	}

	line, err := readLine(bufio.NewReaderSize(stream, maxLine+1))
	if err != nil {
		return TokenAnswer{}, fmt.Errorf("%w: %w", ErrUnanswered, err)
	}

	return parseTokenAnswer(line)
}

// receiveToken reads a token's document, its header already read, and writes hold's
// answer: refused as malformed when the frame cannot be read, and as unsupported when this
// guest holds none. The document is cleared once hold has it.
func receiveToken(stream io.Writer, r *bufio.Reader, header string, hold func([]byte) TokenAnswer) error {
	document, err := readBody(r, header, frameToken, maxTokenFrame)

	var answer TokenAnswer

	switch {
	case err != nil:
		answer = TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonMalformed}
	case hold == nil:
		answer = TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonUnsupported}
	default:
		answer = hold(document)
	}

	clear(document)

	// AN ANSWER OUTSIDE THE CLOSED SET IS NEVER WRITTEN: it is the store's own failure.
	if answer.Outcome != Held && !tokenReasons[answer.Reason] {
		answer = TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonStore}
	}

	if _, werr := io.WriteString(stream, answer.line()); werr != nil {
		return errors.Join(err, fmt.Errorf("guestsecrets: answer the exchange: %w", werr))
	}

	return err
}
