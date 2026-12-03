// Package guestsecrets carries a workspace's secrets from its node to its guest
// (#1008, ADR-043, stage 4): the set as the guest receives it, the exchange the node and
// the guest's receiver speak over vsock, and, in the guest, the store that holds a set
// in a ramfs and the links that place its files.
//
// THE NODE PUSHES, THE GUEST LISTENS. The receiver (`billet guest secrets serve`) is
// root, listens on vsock Port, which Linux reserves to a process holding
// CAP_NET_BIND_SERVICE, and answers the host's CID alone; the node reaches it through
// the jail's own vsock socket, and only once the fork is recorded proved unique and
// released. One exchange is one set: "set <length>" and the set's JSON, answered by one
// line, "applied <unplaced>", "superseded" or "refused <reason>". The same port takes the
// owner's home (home.go) and the workspace's repository token (token.go), each an exchange
// of its own.
//
// WHAT THE RECEIVER SAYS IS ITS GUEST'S WORD, and decides nothing but that guest's own
// state: a node never quotes it, and reads anything it does not know as could-not-tell.
//
// A leaf: the standard library, x/sys/unix and internal/workspacesecret.
package guestsecrets

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/workspacesecret"
)

// Port is the receiver's vsock port: below 1024, so a process in the guest without
// CAP_NET_BIND_SERVICE cannot bind it. Measured on 2026-12-01 on billet's guest kernel
// 6.1.155 in a Firecracker v1.16.1 microVM: root bound 1008, and uid 1000 was refused
// 1008 and 1023 with EACCES and bound 1024 and 5152; the same on Linux 7.0.
const Port = 1008

// ExchangeBound is how long one exchange may take, the set's apply included: a set is
// at most a few MiB written to memory.
const ExchangeBound = time.Minute

// maxFrame bounds a set's encoding: every value in base64, and every name and path
// with its JSON around it, well past what MaxUnion and MaxEntries allow.
const maxFrame = workspacesecret.MaxUnion/3*4 + 8 + workspacesecret.MaxEntries*(2*1024+64) + 1024

// maxLine bounds one line of the exchange's.
const maxLine = 128

// Set is a workspace's whole set of secrets as its guest receives it.
type Set struct {
	Epoch    int64
	Sequence int64
	Entries  []workspacesecret.Delivered
}

// Newer reports whether s is identified after other.
func (s Set) Newer(other Set) bool {
	if s.Epoch != other.Epoch {
		return s.Epoch > other.Epoch
	}

	return s.Sequence > other.Sequence
}

// Same reports whether s and other carry one identity.
func (s Set) Same(other Set) bool { return s.Epoch == other.Epoch && s.Sequence == other.Sequence }

// Check refuses a set with no identity or entries workspacesecret.CheckDelivered refuses.
func (s Set) Check() error {
	if s.Epoch <= 0 || s.Sequence <= 0 {
		return errors.New("guestsecrets: a set with no identity")
	}

	return workspacesecret.CheckDelivered(s.Entries)
}

// LogValue renders a set by its identity and size, never a value.
func (s Set) LogValue() slog.Value {
	return slog.GroupValue(slog.Int64("epoch", s.Epoch), slog.Int64("sequence", s.Sequence),
		slog.Int("entries", len(s.Entries)))
}

// Outcome is what a receiver answered a set.
type Outcome string

const (
	// Applied is a set the guest now holds whole, or held already.
	Applied Outcome = "applied"
	// Superseded is a set older than the one the guest holds, which it kept, answered
	// with the identity it holds: the newer set's delivery is what decides, unless the
	// guest holds one numbered after anything its controller could have sent, which the
	// controller is told (a ledger restored behind its guests).
	Superseded Outcome = "superseded"
	// Refused is a set the guest would not hold, its old one kept whole; or, for a store
	// that could not read back what it had just written, a set held whose links were not
	// placed, which the node reads as could-not-tell either way.
	Refused Outcome = "refused"
)

// The reasons a receiver refuses a set, a closed set.
const (
	// ReasonMalformed is an exchange the receiver could not read as one set.
	ReasonMalformed = "malformed"
	// ReasonRules is a set the rules refuse.
	ReasonRules = "rules"
	// ReasonStore is a set the guest could not write to its ramfs.
	ReasonStore = "store"
	// ReasonConflict is a set of the identity the guest holds with other contents: a
	// controller numbering from a ledger restored behind the guest, which asks again with
	// the next number.
	ReasonConflict = "conflict"
)

var reasons = map[string]bool{ReasonMalformed: true, ReasonRules: true, ReasonStore: true, ReasonConflict: true}

// Answer is a receiver's answer to one set.
type Answer struct {
	Outcome Outcome
	// Reason is a refusal's, one of the closed set.
	Reason string
	// Unplaced is how many of an applied set's files have no link at their path,
	// something else standing there.
	Unplaced int
	// Held is the identity of the set a superseded answer says the guest holds.
	Held Set
}

// line is a as the receiver writes it.
func (a Answer) line() string {
	switch a.Outcome {
	case Applied:
		return string(Applied) + " " + strconv.Itoa(a.Unplaced) + "\n"
	case Superseded:
		return string(Superseded) + " " + strconv.FormatInt(a.Held.Epoch, 10) + " " +
			strconv.FormatInt(a.Held.Sequence, 10) + "\n"
	case Refused:
		return string(Refused) + " " + a.Reason + "\n"
	default:
		return string(a.Outcome) + "\n"
	}
}

// ErrUnanswered is an exchange the receiver did not answer whole: whether the guest
// holds the set cannot be told.
var ErrUnanswered = errors.New("guestsecrets: the receiver did not answer")

// wireSet is a set as the exchange encodes it, values in base64.
type wireSet struct {
	Epoch    int64       `json:"epoch"`
	Sequence int64       `json:"sequence"`
	Entries  []wireEntry `json:"entries"`
}

type wireEntry struct {
	Target string `json:"target"`
	Name   string `json:"name"`
	Value  []byte `json:"value"`
}

// encode is s's frame: its header line and its JSON.
func encode(s Set) ([]byte, error) {
	w := wireSet{Epoch: s.Epoch, Sequence: s.Sequence, Entries: make([]wireEntry, 0, len(s.Entries))}
	for _, e := range s.Entries {
		value := e.Value.Reveal()
		if value == nil {
			value = []byte{}
		}

		w.Entries = append(w.Entries, wireEntry{Target: string(e.Target), Name: e.Name, Value: value})
	}

	body, err := marshal(w)
	if err != nil {
		return nil, fmt.Errorf("guestsecrets: encode the set: %w", err)
	}

	if len(body) > maxFrame {
		return nil, fmt.Errorf("guestsecrets: a set of %d encoded bytes, past the %d a receiver reads", len(body), maxFrame)
	}

	frame := make([]byte, 0, len(body)+32)
	frame = append(frame, frameSet+" "+strconv.Itoa(len(body))+"\n"...)

	return append(frame, body...), nil
}

// marshal is v's JSON with nothing escaped for HTML: encoding/json writes `&`, `<` and
// `>` as six bytes each, which a path may hold a thousand of, and the bounds a frame and
// a record are read to allow a name twice its length (U+2028 and U+2029, three bytes
// each, are written as six whatever is asked).
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer

	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(v); err != nil {
		return nil, err
	}

	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// decode reads one set's frame from r: its header and its JSON, strictly, bounded.
func decode(r *bufio.Reader) (Set, error) {
	header, err := readLine(r)
	if err != nil {
		return Set{}, err
	}

	if !strings.HasPrefix(header, frameSet+" ") {
		return Set{}, errors.New("guestsecrets: the exchange did not begin with a set")
	}

	return decodeSet(r, header)
}

// readBody reads the body a frame's header announces, "<kind> <length>", its length at
// most limit.
func readBody(r *bufio.Reader, header, kind string, limit int) ([]byte, error) {
	size, ok := strings.CutPrefix(header, kind+" ")
	if !ok {
		return nil, fmt.Errorf("guestsecrets: the frame is not a %s", kind)
	}

	n, err := strconv.Atoi(size)
	if err != nil || n <= 0 || n > limit || strconv.Itoa(n) != size {
		return nil, fmt.Errorf("guestsecrets: a %s's length is not one a receiver reads", kind)
	}

	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		clear(body)

		return nil, fmt.Errorf("guestsecrets: read the %s: %w", kind, err)
	}

	return body, nil
}

// decodeSet reads a set's body, its header already read, strictly.
func decodeSet(r *bufio.Reader, header string) (Set, error) {
	body, err := readBody(r, header, frameSet, maxFrame)
	if err != nil {
		return Set{}, err
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	var w wireSet
	if err := dec.Decode(&w); err != nil {
		return Set{}, errors.New("guestsecrets: the set is not one JSON object of a set's fields")
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Set{}, errors.New("guestsecrets: the set is followed by more")
	}

	// WHAT THE SENDER ALWAYS WRITES IS REQUIRED: a set with no entries named is no
	// withdrawal, and an entry with no value is none of an empty one.
	if w.Entries == nil {
		return Set{}, errors.New("guestsecrets: the set names no entries")
	}

	for _, e := range w.Entries {
		if e.Value == nil {
			return Set{}, errors.New("guestsecrets: an entry carries no value")
		}
	}

	s := Set{Epoch: w.Epoch, Sequence: w.Sequence, Entries: make([]workspacesecret.Delivered, 0, len(w.Entries))}
	for _, e := range w.Entries {
		s.Entries = append(s.Entries, workspacesecret.Delivered{Target: workspacesecret.TargetKind(e.Target),
			Name: e.Name, Value: workspacesecret.NewValue(e.Value)})
		clear(e.Value)
	}

	clear(body)

	return s, nil
}

// readLine reads one line of at most maxLine bytes, without its newline.
func readLine(r *bufio.Reader) (string, error) {
	var line []byte

	for {
		b, err := r.ReadByte()
		if err != nil {
			return "", fmt.Errorf("guestsecrets: read a line: %w", err)
		}

		if b == '\n' {
			return string(line), nil
		}

		if len(line) >= maxLine {
			return "", errors.New("guestsecrets: a line past its bound")
		}

		line = append(line, b)
	}
}

// parseAnswer reads a receiver's line, refusing anything but one of its three answers.
func parseAnswer(line string) (Answer, error) {
	word, rest, _ := strings.Cut(line, " ")

	switch Outcome(word) {
	case Applied:
		n, err := strconv.Atoi(rest)
		if err != nil || n < 0 || n > workspacesecret.MaxEntries || strconv.Itoa(n) != rest {
			break
		}

		return Answer{Outcome: Applied, Unplaced: n}, nil
	case Superseded:
		epoch, sequence, ok := strings.Cut(rest, " ")
		e, eerr := strconv.ParseInt(epoch, 10, 64)
		q, qerr := strconv.ParseInt(sequence, 10, 64)

		if ok && eerr == nil && qerr == nil && e > 0 && q > 0 && strconv.FormatInt(e, 10) == epoch &&
			strconv.FormatInt(q, 10) == sequence {
			return Answer{Outcome: Superseded, Held: Set{Epoch: e, Sequence: q}}, nil
		}
	case Refused:
		if reasons[rest] {
			return Answer{Outcome: Refused, Reason: rest}, nil
		}
	}

	return Answer{}, fmt.Errorf("%w: it answered something else", ErrUnanswered)
}

// deadliner is a stream whose reads and writes can be bounded.
type deadliner interface{ SetDeadline(t time.Time) error }

// Push hands set to the receiver at the far end of stream and reads its answer: the
// node's half. Any error is ErrUnanswered or a stream's own, and says the guest may or
// may not hold the set; an Answer is the receiver's word.
func Push(ctx context.Context, stream io.ReadWriter, set Set) (Answer, error) {
	if err := set.Check(); err != nil {
		return Answer{}, err
	}

	frame, err := encode(set)
	if err != nil {
		return Answer{}, err
	}
	defer clear(frame)

	deadline := time.Now().Add(ExchangeBound)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}

	if d, ok := stream.(deadliner); ok {
		if err := d.SetDeadline(deadline); err != nil {
			return Answer{}, fmt.Errorf("guestsecrets: bound the exchange: %w", err)
		}
	}

	if _, err := stream.Write(frame); err != nil {
		return Answer{}, fmt.Errorf("%w: write the set: %w", ErrUnanswered, err)
	}

	line, err := readLine(bufio.NewReaderSize(stream, maxLine+1))
	if err != nil {
		return Answer{}, fmt.Errorf("%w: %w", ErrUnanswered, err)
	}

	return parseAnswer(line)
}

// Handlers are what a receiver does with each kind of exchange: Set applies a
// workspace's secrets, Home mounts its owner's home (#513), and Token holds its repository
// token (#1191). A nil Home or Token refuses every one as one this guest does not take.
type Handlers struct {
	Set   func(Set) Answer
	Home  func(document []byte) HomeAnswer
	Token func(document []byte) TokenAnswer
}

// Receive reads one exchange from stream and writes its handler's answer to it: the
// receiver's half. A set it cannot read or the rules refuse is refused without its
// handler being asked, and a frame of no kind it knows is answered as a malformed set.
func Receive(stream io.ReadWriter, h Handlers) error {
	r := bufio.NewReaderSize(stream, 64<<10)

	header, err := readLine(r)
	if err == nil && strings.HasPrefix(header, frameHome+" ") {
		return receiveHome(stream, r, header, h.Home)
	}

	if err == nil && strings.HasPrefix(header, frameToken+" ") {
		return receiveToken(stream, r, header, h.Token)
	}

	var set Set
	if err == nil {
		set, err = decodeSet(r, header)
	}

	var answer Answer

	switch {
	case err != nil:
		answer = Answer{Outcome: Refused, Reason: ReasonMalformed}
	case set.Check() != nil:
		answer = Answer{Outcome: Refused, Reason: ReasonRules}
	default:
		answer = h.Set(set)
	}

	if _, werr := io.WriteString(stream, answer.line()); werr != nil {
		return errors.Join(err, fmt.Errorf("guestsecrets: answer the exchange: %w", werr))
	}

	return err
}
