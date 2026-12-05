package guestbrowser

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"sync"
	"syscall"
	"time"
)

// THE CONTROL PROTOCOL, ON ControlPort, IS THE NODE'S ALONE. A connection carries one
// request and its reply. A request is one line of JSON, and a start's pack follows it,
// exactly as many bytes as the request says; a reply is one line of JSON, and a saved
// pack follows it the same way, and then nothing. A start answers a launch id, which a
// stop names: a stop retried late can then never end, or save, a later launch. The
// guest's lines are read to a bound, in a closed vocabulary, and nothing else in them
// is believed or quoted.

// State is what the engine is doing.
type State string

// The states. Exited is a browser that ended without being stopped: a crash, or Chrome
// closing itself, whose profile is not saved. Unsaved is a stopped launch whose profile
// is kept, because its pack could not be made or its account could not be proved empty:
// a stop of it asked again, with the save the first asked for or without as it was,
// finishes it.
const (
	StateIdle     State = "idle"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
	StateExited   State = "exited"
	StateUnsaved  State = "unsaved"
)

var states = []State{StateIdle, StateStarting, StateRunning, StateStopping, StateExited, StateUnsaved}

// Started is a start's answer: the product Chrome reported, which the engine has
// already held to the identity, the launch a stop names, and the identity the engine
// verified. A start that learned answers that identity over the wire, its guest fields
// as the guest reported them (#1022); one that did not answers none.
type Started struct {
	Product  string
	Launch   string
	Identity Identity
}

// Report is what the engine is doing, and for which launch ("" when idle).
type Report struct {
	State  State
	Launch string
}

// Saved is a stop's pack: its size and its bytes, which the caller closes.
type Saved struct {
	Size int64
	Body io.ReadCloser
}

// Browsers is the engine as the control server drives it.
type Browsers interface {
	// Start launches from id, restoring pack first when it is not nil, and answers once
	// the identity is verified on a page. With learn, id names no guest field and the
	// engine reads each from its page (GuestFields) before it verifies the rest.
	Start(ctx context.Context, id Identity, learn bool, pack io.Reader) (Started, error)
	// Stop ends launch's browser and, if save, packs its profile. A save asked of a
	// launch that already stopped with one answers that pack again, so a node that lost
	// the answer asks again and hears it; a launch that is not the engine's is
	// ErrNotRunning, and nothing else is touched.
	Stop(ctx context.Context, launch string, save bool) (*Saved, error)
	// Status is what the engine is doing now.
	Status() Report
	// Probe opens p's URL in a page of launch's browser and answers whether its profile is
	// signed in (#1032); a launch that is not the engine's running one is ErrNotRunning.
	Probe(ctx context.Context, launch string, p Probe) (ProbeAnswer, error)
}

// The operations.
const (
	opStart  = "start"
	opStop   = "stop"
	opStatus = "status"
	opProbe  = "probe"
)

// The control protocol's bounds. The node bounds each operation by these whatever its
// caller's context says, as the guest does.
const (
	maxRequestLine = 64 << 10
	maxReplyLine   = 4 << 10
	requestBound   = 30 * time.Second
	transferBound  = 10 * time.Minute
	// lingerBound bounds reading past a pack a start was refused before reading.
	lingerBound = time.Minute
	startBound  = 2 * time.Minute
	// stopBound is a stop's whole bound: Chrome's close and exit, the display's, and the
	// account's processes ended, with room to spare.
	stopBound       = 90 * time.Second
	maxControlConns = 4
)

type controlRequest struct {
	Op       string          `json:"op"`
	Identity json.RawMessage `json:"identity,omitempty"`
	Profile  int64           `json:"profile,omitempty"`
	Save     bool            `json:"save,omitempty"`
	Launch   string          `json:"launch,omitempty"`
	// Learn asks a start to read the guest fields from its page (#1022). SAID, NEVER
	// INFERRED from fields left empty: a start that pins an identity never becomes one
	// that learns. An engine older than it refuses the request (strict decoding).
	Learn bool `json:"learn,omitempty"`
	// URL, SignedIn, SignedOut and Within are a probe's (#1032), Within in milliseconds:
	// an engine older than it refuses them (strict decoding), which the node answers as
	// a probe not offered.
	URL       string `json:"url,omitempty"`
	SignedIn  string `json:"signed_in,omitempty"`
	SignedOut string `json:"signed_out,omitempty"`
	Within    int64  `json:"within,omitempty"`
}

// probing says req carries any of a probe's fields, which only a probe may.
func (req controlRequest) probing() bool {
	return req.URL != "" || req.SignedIn != "" || req.SignedOut != "" || req.Within != 0
}

type controlReply struct {
	OK       bool            `json:"ok"`
	Error    Code            `json:"error,omitempty"`
	Field    string          `json:"field,omitempty"`
	State    State           `json:"state,omitempty"`
	Product  string          `json:"product,omitempty"`
	Profile  int64           `json:"profile,omitempty"`
	Launch   string          `json:"launch,omitempty"`
	Identity json.RawMessage `json:"identity,omitempty"`
	// Answer and Reason are a probe's answer (#1032), each from its closed vocabulary.
	Answer ProbeResult `json:"answer,omitempty"`
	Reason ProbeReason `json:"reason,omitempty"`
}

var (
	// productShape is what a product may look like on the node's side.
	productShape = regexp.MustCompile(`^Chrome/\d{1,4}(\.\d{1,6}){3}$`)
	// launchShape is a launch id: 32 lowercase hex digits.
	launchShape = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// newLaunch is a fresh launch id.
func newLaunch() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}

	return hex.EncodeToString(b), nil
}

// readLine reads one line of at most limit bytes, without its newline.
func readLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte

	for {
		chunk, err := r.ReadSlice('\n')
		if len(line)+len(chunk) > limit+1 {
			return nil, ErrRequestInvalid
		}

		line = append(line, chunk...)

		if err == nil {
			return bytes.TrimSuffix(line, []byte{'\n'}), nil
		}

		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

// decodeStrict decodes one JSON value with no field it does not name.
func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	if err := dec.Decode(v); err != nil {
		return err
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}

	return nil
}

func writeReply(w io.Writer, r controlReply) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}

	_, err = w.Write(append(body, '\n'))

	return err
}

// refused is the reply that refuses with err.
func refused(err error) controlReply {
	code, field := refusal(err)

	return controlReply{Error: code, Field: field}
}

// exactReader reads exactly n bytes of r: an end before them is io.ErrUnexpectedEOF,
// never an ordinary end, so a pack cut short is never a shorter pack.
type exactReader struct {
	r io.Reader
	n int64
}

func (e *exactReader) Read(p []byte) (int, error) {
	if e.n <= 0 {
		return 0, io.EOF
	}

	if int64(len(p)) > e.n {
		p = p[:e.n]
	}

	n, err := e.r.Read(p)
	e.n -= int64(n)

	if errors.Is(err, io.EOF) && e.n > 0 {
		return n, io.ErrUnexpectedEOF
	}

	if e.n == 0 && errors.Is(err, io.EOF) {
		err = nil
	}

	return n, err
}

// ServeControl answers the node on l until ctx ends, a few connections at a time, each
// one request. When ctx ends it closes l and every connection, and returns once each
// has ended.
func ServeControl(ctx context.Context, l net.Listener, b Browsers, log *slog.Logger) error {
	conns := newConnSet(ctx, l)
	defer conns.wait()

	slots := make(chan struct{}, maxControlConns)

	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}

			if errors.Is(err, net.ErrClosed) {
				return err
			}

			log.Warn("could not accept a control connection; trying again", "error", err)
			sleepCtx(ctx, time.Second)

			continue
		}

		select {
		case slots <- struct{}{}:
		default:
			_ = conn.Close()

			continue
		}

		conns.serve(conn, func() {
			defer func() { <-slots }()

			answerControl(ctx, conn, b, log)
		})
	}
}

// answerControl answers one request on conn: one reply, and a saved pack after it.
func answerControl(ctx context.Context, conn net.Conn, b Browsers, log *slog.Logger) {
	if err := conn.SetDeadline(time.Now().Add(requestBound)); err != nil {
		return
	}

	br := bufio.NewReaderSize(conn, 4096)

	line, err := readLine(br, maxRequestLine)
	if err != nil {
		return
	}

	var (
		req    controlRequest
		reply  controlReply
		saved  *Saved
		unread *exactReader
	)

	switch {
	case decodeStrict(line, &req) != nil:
		reply = refused(ErrRequestInvalid)
	case req.Op == opStatus:
		reply = answerStatus(req, b)
	case req.Op == opStart:
		reply, unread = answerStart(ctx, conn, br, req, b, log)
	case req.Op == opStop:
		reply, saved = answerStop(ctx, conn, req, b, log)
	case req.Op == opProbe:
		reply = answerProbe(ctx, conn, req, b, log)
	default:
		reply = refused(ErrRequestInvalid)
	}

	if saved != nil {
		defer saved.Body.Close()
	}

	if err := writeReply(conn, reply); err != nil {
		log.Info("a reply did not reach the node", "error", err)

		return
	}

	if unread != nil && unread.n > 0 {
		lingerOver(conn, unread)
	}

	if saved == nil {
		return
	}

	if _, err := io.CopyN(conn, saved.Body, saved.Size); err != nil {
		log.Info("a saved profile did not reach the node", "error", err)
	}
}

// extend moves conn's deadline to d from now; the one already set still bounds it if
// this fails.
func extend(conn net.Conn, d time.Duration, log *slog.Logger) {
	if err := conn.SetDeadline(time.Now().Add(d)); err != nil {
		log.Info("could not extend a control connection's deadline", "error", err)
	}
}

func answerStatus(req controlRequest, b Browsers) controlReply {
	if len(req.Identity) != 0 || req.Profile != 0 || req.Save || req.Launch != "" || req.Learn || req.probing() {
		return refused(ErrRequestInvalid)
	}

	s := b.Status()

	return controlReply{OK: true, State: s.State, Launch: s.Launch}
}

// answerStart answers a start, and the pack as far as it was read: a refusal before
// the pack was read whole leaves the rest of it to be read past.
func answerStart(ctx context.Context, conn net.Conn, br *bufio.Reader, req controlRequest, b Browsers,
	log *slog.Logger,
) (controlReply, *exactReader) {
	if req.Save || req.Profile < 0 || req.Launch != "" || req.probing() {
		return refused(ErrRequestInvalid), nil
	}

	pack := &exactReader{r: br, n: max(req.Profile, 0)}

	decode := DecodeIdentity
	if req.Learn {
		decode = DecodeChosenIdentity
	}

	id, err := decode(req.Identity)
	if err != nil {
		return refused(err), pack
	}

	if req.Profile > MaxPack {
		return refused(ErrPackTooLarge), nil
	}

	extend(conn, transferBound+startBound, log)

	var source io.Reader
	if req.Profile > 0 {
		source = pack
	}

	started, err := b.Start(ctx, id, req.Learn, source)
	if err != nil {
		log.Info("a start was refused", "code", string(firstCode(err)))

		return refused(err), pack
	}

	reply := controlReply{OK: true, State: StateRunning, Product: started.Product, Launch: started.Launch}

	// THE IDENTITY ONLY TO A START THAT LEARNED: one that pinned it was answered by its
	// verification, and its reply keeps the shape it always had.
	if req.Learn {
		learned, err := json.Marshal(started.Identity)
		if err != nil {
			return refused(ErrInternal), pack
		}

		reply.Identity = learned
	}

	return reply, pack
}

// lingerOver reads past what is left of a pack the start was refused before reading,
// within lingerBound, after saying it will send nothing more. A connection closed on
// bytes it never read is reset, and a reset can take the refusal already sent with it
// before the node reads it (TCP does; the guest's transport is not the engine's to
// assume otherwise).
func lingerOver(conn net.Conn, rest *exactReader) {
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite() //nolint:errcheck // the close that follows ends it anyway
	}

	if conn.SetDeadline(time.Now().Add(lingerBound)) != nil {
		return
	}

	_, _ = io.Copy(io.Discard, rest) //nolint:errcheck // what is read past is discarded, however it ends
}

func answerStop(ctx context.Context, conn net.Conn, req controlRequest, b Browsers,
	log *slog.Logger,
) (controlReply, *Saved) {
	if len(req.Identity) != 0 || req.Profile != 0 || req.Learn || req.probing() || !launchShape.MatchString(req.Launch) {
		return refused(ErrRequestInvalid), nil
	}

	extend(conn, stopBound, log)

	saved, err := b.Stop(ctx, req.Launch, req.Save)
	if err != nil {
		log.Info("a stop was refused", "code", string(firstCode(err)))

		return refused(err), nil
	}

	if saved == nil {
		return controlReply{OK: true, State: StateIdle}, nil
	}

	extend(conn, transferBound, log)

	return controlReply{OK: true, State: StateIdle, Profile: saved.Size}, saved
}

// answerProbe answers a probe of the running launch the request names (#1032), held to the
// probe's grammar and its bound; nothing of the page is logged.
func answerProbe(ctx context.Context, conn net.Conn, req controlRequest, b Browsers, log *slog.Logger,
) controlReply {
	p := Probe{URL: req.URL, SignedIn: req.SignedIn, SignedOut: req.SignedOut,
		Within: time.Duration(req.Within) * time.Millisecond}

	if len(req.Identity) != 0 || req.Profile != 0 || req.Save || req.Learn || !launchShape.MatchString(req.Launch) ||
		CheckProbe(p) != nil {
		return refused(ErrRequestInvalid)
	}

	extend(conn, p.Within+requestBound, log)

	answer, err := b.Probe(ctx, req.Launch, p)
	if err != nil {
		log.Info("a probe was refused", "code", string(firstCode(err)))

		return refused(err)
	}

	if !answer.valid() {
		return refused(ErrInternal)
	}

	return controlReply{OK: true, State: StateRunning, Launch: req.Launch, Answer: answer.Result, Reason: answer.Reason}
}

// firstCode is err's code, for a log line that carries nothing else of it.
func firstCode(err error) Code {
	code, _ := refusal(err)

	return code
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// THE NODE'S HALF.

// bound ties conn to ctx, and to d from now whatever ctx says: the earlier deadline,
// and a close when ctx ends first. A connection that takes no deadline is refused
// before anything is sent on it: the node's own bound is not the guest's to remove.
func bound(ctx context.Context, conn net.Conn, d time.Duration) (func() bool, error) {
	deadline := time.Now().Add(d)
	if set, ok := ctx.Deadline(); ok && set.Before(deadline) {
		deadline = set
	}

	if err := conn.SetDeadline(deadline); err != nil {
		return nil, fmt.Errorf("guestbrowser: the connection takes no deadline: %w", err)
	}

	return context.AfterFunc(ctx, func() { _ = conn.Close() }), nil
}

// identityFields are the codes a refusal may name a field with.
var identityFields = []Code{CodeIdentityInvalid, CodeIdentityMismatch}

// The refusals each request may meet; any other is a guest that does not follow the
// protocol.
var (
	startRefusals = []Code{CodeNotUnique, CodeIdentityInvalid, CodeIdentityMismatch, CodeChromeAbsent,
		CodeStartFailed, CodeBusy, CodePackInvalid, CodePackTooLarge, CodeRequestInvalid, CodeInternal}
	stopRefusals = []Code{CodeBusy, CodeNotRunning, CodeRequestInvalid, CodeInternal}
	// saveRefusals are a stop's with a save besides: only a save can find the exit
	// unclean or the pack not one.
	saveRefusals = []Code{CodeBusy, CodeNotRunning, CodeUncleanExit, CodePackInvalid, CodePackTooLarge,
		CodeRequestInvalid, CodeInternal}
	statusRefusals = []Code{CodeRequestInvalid, CodeInternal}
	// probeRefusals are a probe's: its launch busy or not running, or a request the
	// engine does not take, which is also an engine older than the probe (#1032).
	probeRefusals = []Code{CodeBusy, CodeNotRunning, CodeRequestInvalid, CodeInternal}
)

// replyNames are a reply's members, by the one spelling each has.
var replyNames = []string{"ok", "error", "field", "state", "product", "profile", "launch", "identity", "answer", "reason"}

// The members a refusal may carry, and a success; ok is both's.
var (
	refusalNames = []string{"ok", "error", "field"}
	successNames = []string{"ok", "state", "product", "profile", "launch", "identity", "answer", "reason"}
)

// replyMembers answers the members line names, if it is one JSON object naming each of
// them once, by its own spelling (the decoder would take another case as the same
// member) and of its own type (null would decode as its zero), ok among them.
func replyMembers(line []byte) (map[string]bool, bool) {
	dec := json.NewDecoder(bytes.NewReader(line))

	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}

	seen := map[string]bool{}

	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, false
		}

		key, ok := t.(string)
		if !ok || seen[key] || !slices.Contains(replyNames, key) {
			return nil, false
		}

		seen[key] = true

		var value json.RawMessage
		if dec.Decode(&value) != nil || len(value) == 0 {
			return nil, false
		}

		switch key {
		case "ok":
			ok = string(value) == "true" || string(value) == "false"
		case "profile":
			ok = value[0] == '-' || (value[0] >= '0' && value[0] <= '9')
		case "identity":
			ok = value[0] == '{'
		default:
			ok = value[0] == '"'
		}

		if !ok {
			return nil, false
		}
	}

	return seen, seen["ok"]
}

// onlyOf says every member in seen is one of names.
func onlyOf(seen map[string]bool, names []string) bool {
	for name := range seen {
		if !slices.Contains(names, name) {
			return false
		}
	}

	return true
}

// expect is what a request may be answered: the refusals it can meet, the members its
// success carries and those it may, and whether a reset after the reply ends it, as it
// does for a start whose guest hung up on the rest of a pack.
type expect struct {
	refusals  []Code
	members   []string
	optional  []string
	resetEnds bool
}

// carries says seen is members, and of optional what it holds, and nothing else.
func (w expect) carries(seen map[string]bool) bool {
	for _, m := range w.members {
		if !seen[m] {
			return false
		}
	}

	for m := range seen {
		if !slices.Contains(w.members, m) && !slices.Contains(w.optional, m) {
			return false
		}
	}

	return true
}

// endsHere says br holds nothing more: the guest wrote its reply and hung up, by an end,
// or where resetEnds by a reset of a guest that hung up on what it did not read. A
// deadline, or a connection the node itself closed, cannot tell, and is not an end.
func endsHere(br *bufio.Reader, resetEnds bool) bool {
	_, err := br.ReadByte()

	return errors.Is(err, io.EOF) || (resetEnds && errors.Is(err, syscall.ECONNRESET))
}

// readReply reads the guest's one reply line and holds it to the vocabulary and to its
// shape: a refusal carries a code and, for an identity, one of Fields, and nothing a
// success carries; a success carries no refusal. A refusal is its code's sentinel;
// anything else the node cannot read is ErrUnknown. Nothing of what the guest wrote is
// quoted.
func readReply(br *bufio.Reader, want expect) (controlReply, error) {
	line, err := readLine(br, maxReplyLine)
	if err != nil {
		return controlReply{}, fmt.Errorf("%w: the guest's reply did not arrive whole", ErrUnknown)
	}

	var r controlReply

	seen, ok := replyMembers(line)
	if !ok || decodeStrict(line, &r) != nil {
		return controlReply{}, ErrUnknown
	}

	if !r.OK {
		// A REFUSAL IS ITS CODE, ONE ITS REQUEST CAN MEET, a field where its code names
		// one (a mismatch always does), nothing a success carries, and then the end.
		if !onlyOf(seen, refusalNames) || !slices.Contains(want.refusals, r.Error) ||
			(r.Error == CodeIdentityMismatch && r.Field == "") ||
			(seen["field"] && (!slices.Contains(identityFields, r.Error) || !slices.Contains(Fields, r.Field))) ||
			(r.Field != "" && (!slices.Contains(identityFields, r.Error) || !slices.Contains(Fields, r.Field))) ||
			!endsHere(br, want.resetEnds) {
			return controlReply{}, ErrUnknown
		}

		return controlReply{}, &Error{Code: r.Error, Field: r.Field}
	}

	if !onlyOf(seen, successNames) || !want.carries(seen) || !slices.Contains(states, r.State) ||
		(r.Product != "" && !productShape.MatchString(r.Product)) ||
		(seen["launch"] && !launchShape.MatchString(r.Launch)) || r.Profile < 0 || r.Profile > MaxPack ||
		(seen["answer"] && !(ProbeAnswer{Result: r.Answer, Reason: r.Reason}).valid()) ||
		(seen["reason"] && !seen["answer"]) {
		return controlReply{}, ErrUnknown
	}

	return r, nil
}

func sendRequest(conn net.Conn, req controlRequest) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}

	if len(body) > maxRequestLine {
		return ErrIdentityInvalid
	}

	_, err = conn.Write(append(body, '\n'))

	return err
}

// Start asks the engine on conn to start from id, with the size bytes of pack restored
// first when pack is not nil, and answers with the launch, whose product is id's build.
// conn carries this one request.
//
// THE PACK'S SOURCE IS THE NODE'S OWN, and must not stall: a refusal or the deadline
// closes the connection, which ends a write, but a read of the source is the source's.
func Start(ctx context.Context, conn net.Conn, id Identity, pack io.Reader, size int64) (Started, error) {
	return start(ctx, conn, id, false, pack, size)
}

// StartLearning is Start for a launch whose guest fields the engine reads from its page
// (#1022): id's guest fields are cleared before it is sent, and the answer's Identity is
// the identity the engine verified, its guest fields as the guest reported them (shown
// as the guest's, and pinned by a context, #1023) and every other field exactly id's. An
// engine that cannot learn is ErrEngineTooOld.
func StartLearning(ctx context.Context, conn net.Conn, id Identity, pack io.Reader, size int64) (Started, error) {
	started, err := start(ctx, conn, id.Chosen(), true, pack, size)
	if errors.Is(err, ErrRequestInvalid) {
		return Started{}, fmt.Errorf("%w: %w", ErrEngineTooOld, err)
	}

	return started, err
}

// start is Start and StartLearning.
func start(ctx context.Context, conn net.Conn, id Identity, learn bool, pack io.Reader, size int64,
) (Started, error) {
	unbind, err := bound(ctx, conn, requestBound+transferBound+startBound)
	if err != nil {
		return Started{}, err
	}
	defer unbind()

	if pack == nil {
		size = 0
	}

	if size < 0 || size > MaxPack {
		return Started{}, ErrPackTooLarge
	}

	// A PACK OF NO BYTES IS NONE AT ALL to the guest, which would start a fresh profile
	// and answer success for a saved one: a restore of one is refused here.
	if pack != nil && size == 0 {
		return Started{}, ErrPackInvalid
	}

	ident, err := json.Marshal(id)
	if err != nil {
		return Started{}, err
	}

	if err := sendRequest(conn, controlRequest{Op: opStart, Identity: ident, Profile: size, Learn: learn}); err != nil {
		return Started{}, err
	}

	// THE PACK IS WRITTEN WHILE THE REPLY IS READ: a guest that refuses before reading it
	// (busy, not unique) answers and hangs up, and that answer is the one to return,
	// not the write it cut short, so a write the guest refused leaves the connection to
	// the reply's reading. A pack whose source ended early or failed closes it, so the
	// guest is not left waiting for the rest and never takes a part for the whole.
	written := make(chan error, 1)
	src := &sourceReader{r: pack, left: size}

	go func() {
		if size == 0 {
			written <- nil

			return
		}

		_, err := io.CopyN(conn, src, size)
		if err != nil && (src.failed() || errors.Is(err, io.EOF)) {
			_ = conn.Close()
		}

		written <- err
	}()

	// A START WITHOUT A PACK CANNOT BE REFUSED FOR ONE.
	refusals := startRefusals
	if size == 0 {
		refusals = slices.DeleteFunc(slices.Clone(refusals), func(c Code) bool {
			return c == CodePackInvalid || c == CodePackTooLarge
		})
	}

	br := bufio.NewReader(conn)

	// A START THAT LEARNED ANSWERS ITS IDENTITY, and one that did not answers none.
	members := []string{"ok", "state", "product", "launch"}
	if learn {
		members = append(members, "identity")
	}

	r, err := readReply(br, expect{refusals: refusals, members: members, resetEnds: true})
	if err != nil {
		_ = conn.Close()
		<-written

		// THE NODE'S OWN PACK FAILING IS SAID AS ITS OWN; otherwise what the guest
		// answered, or could not be read, is the answer, and a write the close cut short
		// says nothing more.
		if err := src.failure(); err != nil {
			return Started{}, fmt.Errorf("guestbrowser: read the pack to send: %w", err)
		}

		return Started{}, err
	}

	if err := <-written; err != nil {
		if serr := src.failure(); serr != nil {
			return Started{}, fmt.Errorf("guestbrowser: read the pack to send: %w", serr)
		}

		return Started{}, err
	}

	verified := id.withDefaults()

	// WHAT IT LEARNED IS A WHOLE IDENTITY THE ENGINE COULD APPLY, every chosen field the
	// one asked for: only the guest fields are the guest's to say.
	if learn {
		answered, err := DecodeIdentity(r.Identity)
		if err != nil || !SameChoices(answered, id) {
			return Started{}, fmt.Errorf("%w: the identity the guest learned is not one it was asked for", ErrUnknown)
		}

		verified = answered
	}

	if r.State != StateRunning || r.Product != verified.product() || !launchShape.MatchString(r.Launch) ||
		r.Profile != 0 || !endsHere(br, false) {
		return Started{}, ErrUnknown
	}

	return Started{Product: r.Product, Launch: r.Launch, Identity: verified}, nil
}

// Stop asks the engine on conn to stop launch's browser, and when save to write its
// packed profile to w; it answers with the pack's size, which is zero without a save.
// What w was written is a pack only when Stop returns nil: one that arrived whole, with
// nothing after it. On an error the caller discards it.
func Stop(ctx context.Context, conn net.Conn, launch string, save bool, w io.Writer) (int64, error) {
	if !launchShape.MatchString(launch) || (save && w == nil) {
		return 0, ErrRequestInvalid
	}

	unbind, err := bound(ctx, conn, requestBound+stopBound+transferBound)
	if err != nil {
		return 0, err
	}
	defer unbind()

	if err := sendRequest(conn, controlRequest{Op: opStop, Save: save, Launch: launch}); err != nil {
		return 0, err
	}

	br := bufio.NewReader(conn)

	refusals := stopRefusals
	if save {
		refusals = saveRefusals
	}

	// A SAVE'S ANSWER CARRIES ITS PACK'S SIZE; A DISCARD'S, NONE.
	members := []string{"ok", "state"}
	if save {
		members = append(members, "profile")
	}

	r, err := readReply(br, expect{refusals: refusals, members: members})
	if err != nil {
		return 0, err
	}

	if r.State != StateIdle || r.Product != "" || r.Launch != "" || len(r.Identity) != 0 || (!save && r.Profile != 0) ||
		(save && r.Profile == 0) {
		return 0, ErrUnknown
	}

	if r.Profile == 0 {
		if !endsHere(br, false) {
			return 0, ErrUnknown
		}

		return 0, nil
	}

	// THE NODE'S OWN FAILURE IS ITS OWN: a destination that could not be written (a full
	// disk) is said as that, never as a guest that sent too little.
	dst := &destination{w: w}

	n, err := io.CopyN(dst, br, r.Profile)
	if dst.err != nil {
		return n, fmt.Errorf("guestbrowser: write the saved profile: %w", dst.err)
	}

	if err != nil {
		return n, fmt.Errorf("%w: the saved profile did not arrive whole", ErrUnknown)
	}

	if !endsHere(br, false) {
		return n, fmt.Errorf("%w: the saved profile did not end where it said", ErrUnknown)
	}

	return n, nil
}

// sourceReader is the node's pack for a start, remembering its own failure. The bytes
// a failing read handed back with its error are withheld: sent, they could complete the
// pack the guest is counting, and a pack the node could not read whole would be taken
// as one.
type sourceReader struct {
	r    io.Reader
	left int64
	mu   sync.Mutex
	err  error
}

func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	s.left -= int64(n)

	switch {
	case err != nil && !errors.Is(err, io.EOF):
		s.fail(err)

		return 0, err
	case errors.Is(err, io.EOF) && s.left > 0:
		// AN END BEFORE THE SIZE IT WAS GIVEN AS is the node's pack falling short.
		s.fail(io.ErrUnexpectedEOF)
	}

	return n, err
}

func (s *sourceReader) fail(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

func (s *sourceReader) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.err
}

func (s *sourceReader) failed() bool { return s.failure() != nil }

// destination is the node's writer for a saved pack, remembering its own failure.
type destination struct {
	w   io.Writer
	err error
}

func (d *destination) Write(p []byte) (int, error) {
	n, err := d.w.Write(p)
	if err != nil {
		d.err = err
	}

	return n, err
}

// launchless says state is one with no launch to name: idle, and starting, whose launch
// is not yet made.
func launchless(state State) bool { return state == StateIdle || state == StateStarting }

// ProbeOn asks the engine on conn to probe launch's browser with p (#1032), and answers
// what it found. conn carries this one request. An engine older than the probe refuses
// the request, which is ErrEngineTooOld; anything the node cannot read is ErrUnknown,
// and nothing of what the guest wrote is quoted.
func ProbeOn(ctx context.Context, conn net.Conn, launch string, p Probe) (ProbeAnswer, error) {
	if !launchShape.MatchString(launch) || CheckProbe(p) != nil {
		return ProbeAnswer{}, ErrRequestInvalid
	}

	unbind, err := bound(ctx, conn, requestBound+p.Within+probeCloseBound)
	if err != nil {
		return ProbeAnswer{}, err
	}
	defer unbind()

	if err := sendRequest(conn, controlRequest{Op: opProbe, Launch: launch, URL: p.URL, SignedIn: p.SignedIn,
		SignedOut: p.SignedOut, Within: p.Within.Milliseconds()}); err != nil {
		return ProbeAnswer{}, err
	}

	br := bufio.NewReader(conn)

	r, err := readReply(br, expect{refusals: probeRefusals, members: []string{"ok", "state", "launch", "answer"},
		optional: []string{"reason"}})

	switch {
	case errors.Is(err, ErrRequestInvalid):
		// THE NODE SENT A PROBE ITS OWN GRAMMAR TAKES, so a refusal of it is an engine that
		// does not know the probe.
		return ProbeAnswer{}, fmt.Errorf("%w: %w", ErrEngineTooOld, err)
	case err != nil:
		return ProbeAnswer{}, err
	}

	if r.State != StateRunning || r.Launch != launch || r.Product != "" || r.Profile != 0 || len(r.Identity) != 0 ||
		!endsHere(br, false) {
		return ProbeAnswer{}, ErrUnknown
	}

	return ProbeAnswer{Result: r.Answer, Reason: r.Reason}, nil
}

// Status asks the engine on conn what it is doing.
func Status(ctx context.Context, conn net.Conn) (Report, error) {
	unbind, err := bound(ctx, conn, requestBound)
	if err != nil {
		return Report{}, err
	}
	defer unbind()

	if err := sendRequest(conn, controlRequest{Op: opStatus}); err != nil {
		return Report{}, err
	}

	br := bufio.NewReader(conn)

	r, err := readReply(br, expect{refusals: statusRefusals, members: []string{"ok", "state"}, optional: []string{"launch"}})
	if err != nil {
		return Report{}, err
	}

	if r.Product != "" || r.Profile != 0 || len(r.Identity) != 0 || launchless(r.State) != (r.Launch == "") ||
		!endsHere(br, false) {
		return Report{}, ErrUnknown
	}

	return Report{State: r.State, Launch: r.Launch}, nil
}
