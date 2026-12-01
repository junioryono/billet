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
// closing itself, whose profile is not saved. Unsaved is a browser stopped cleanly
// whose pack could not be made: its profile is kept for a save asked again.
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
// already held to the identity, and the launch a stop names.
type Started struct {
	Product string
	Launch  string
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
	// the identity is verified on a page.
	Start(ctx context.Context, id Identity, pack io.Reader) (Started, error)
	// Stop ends launch's browser and, if save, packs its profile. A save asked of a
	// launch that already stopped with one answers that pack again, so a node that lost
	// the answer asks again and hears it; a launch that is not the engine's is
	// ErrNotRunning, and nothing else is touched.
	Stop(ctx context.Context, launch string, save bool) (*Saved, error)
	// Status is what the engine is doing now.
	Status() Report
}

// The operations.
const (
	opStart  = "start"
	opStop   = "stop"
	opStatus = "status"
)

// The control protocol's bounds. The node bounds each operation by these whatever its
// caller's context says, as the guest does.
const (
	maxRequestLine  = 64 << 10
	maxReplyLine    = 4 << 10
	requestBound    = 30 * time.Second
	transferBound   = 10 * time.Minute
	startBound      = 2 * time.Minute
	stopBound       = time.Minute
	maxControlConns = 4
)

type controlRequest struct {
	Op       string          `json:"op"`
	Identity json.RawMessage `json:"identity,omitempty"`
	Profile  int64           `json:"profile,omitempty"`
	Save     bool            `json:"save,omitempty"`
	Launch   string          `json:"launch,omitempty"`
}

type controlReply struct {
	OK      bool   `json:"ok"`
	Error   Code   `json:"error,omitempty"`
	Field   string `json:"field,omitempty"`
	State   State  `json:"state,omitempty"`
	Product string `json:"product,omitempty"`
	Profile int64  `json:"profile,omitempty"`
	Launch  string `json:"launch,omitempty"`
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
		req   controlRequest
		reply controlReply
		saved *Saved
	)

	switch {
	case decodeStrict(line, &req) != nil:
		reply = refused(ErrRequestInvalid)
	case req.Op == opStatus:
		reply = answerStatus(req, b)
	case req.Op == opStart:
		reply = answerStart(ctx, conn, br, req, b, log)
	case req.Op == opStop:
		reply, saved = answerStop(ctx, conn, req, b, log)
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
	if len(req.Identity) != 0 || req.Profile != 0 || req.Save || req.Launch != "" {
		return refused(ErrRequestInvalid)
	}

	s := b.Status()

	return controlReply{OK: true, State: s.State, Launch: s.Launch}
}

func answerStart(ctx context.Context, conn net.Conn, br *bufio.Reader, req controlRequest, b Browsers,
	log *slog.Logger,
) controlReply {
	if req.Save || req.Profile < 0 || req.Launch != "" {
		return refused(ErrRequestInvalid)
	}

	id, err := DecodeIdentity(req.Identity)
	if err != nil {
		return refused(err)
	}

	if req.Profile > MaxPack {
		return refused(ErrPackTooLarge)
	}

	var pack io.Reader
	if req.Profile > 0 {
		pack = &exactReader{r: br, n: req.Profile}
	}

	extend(conn, transferBound+startBound, log)

	started, err := b.Start(ctx, id, pack)
	if err != nil {
		log.Info("a start was refused", "code", string(firstCode(err)))

		return refused(err)
	}

	return controlReply{OK: true, State: StateRunning, Product: started.Product, Launch: started.Launch}
}

func answerStop(ctx context.Context, conn net.Conn, req controlRequest, b Browsers,
	log *slog.Logger,
) (controlReply, *Saved) {
	if len(req.Identity) != 0 || req.Profile != 0 || !launchShape.MatchString(req.Launch) {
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
// and a close when ctx ends first.
func bound(ctx context.Context, conn net.Conn, d time.Duration) func() bool {
	deadline := time.Now().Add(d)
	if set, ok := ctx.Deadline(); ok && set.Before(deadline) {
		deadline = set
	}

	_ = conn.SetDeadline(deadline) //nolint:errcheck // the close below still ends it

	return context.AfterFunc(ctx, func() { _ = conn.Close() })
}

// identityFields are the codes a refusal may name a field with.
var identityFields = []Code{CodeIdentityInvalid, CodeIdentityMismatch}

// readReply reads the guest's one reply line and holds it to the vocabulary and to its
// shape: a refusal carries a code and, for an identity, one of Fields, and nothing a
// success carries; a success carries no refusal. A refusal is its code's sentinel;
// anything else the node cannot read is ErrUnknown. Nothing of what the guest wrote is
// quoted.
func readReply(br *bufio.Reader) (controlReply, error) {
	line, err := readLine(br, maxReplyLine)
	if err != nil {
		return controlReply{}, fmt.Errorf("%w: the guest's reply did not arrive whole", ErrUnknown)
	}

	var r controlReply
	if decodeStrict(line, &r) != nil {
		return controlReply{}, ErrUnknown
	}

	if !r.OK {
		if !known(r.Error) || r.State != "" || r.Product != "" || r.Profile != 0 || r.Launch != "" ||
			(r.Field != "" && (!slices.Contains(identityFields, r.Error) || !slices.Contains(Fields, r.Field))) {
			return controlReply{}, ErrUnknown
		}

		return controlReply{}, &Error{Code: r.Error, Field: r.Field}
	}

	if r.Error != "" || r.Field != "" || !slices.Contains(states, r.State) ||
		(r.Product != "" && !productShape.MatchString(r.Product)) ||
		(r.Launch != "" && !launchShape.MatchString(r.Launch)) || r.Profile < 0 || r.Profile > MaxPack {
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
func Start(ctx context.Context, conn net.Conn, id Identity, pack io.Reader, size int64) (Started, error) {
	unbind := bound(ctx, conn, requestBound+transferBound+startBound)
	defer unbind()

	if pack == nil {
		size = 0
	}

	if size < 0 || size > MaxPack {
		return Started{}, ErrPackTooLarge
	}

	ident, err := json.Marshal(id)
	if err != nil {
		return Started{}, err
	}

	if err := sendRequest(conn, controlRequest{Op: opStart, Identity: ident, Profile: size}); err != nil {
		return Started{}, err
	}

	// THE PACK IS WRITTEN WHILE THE REPLY IS READ: a guest that refuses before reading it
	// (busy, not unique) answers and hangs up, and that answer is the one to return,
	// not the write it cut short. A pack that ends early closes the connection, so the
	// guest is not left waiting for the rest.
	written := make(chan error, 1)

	go func() {
		if size == 0 {
			written <- nil

			return
		}

		_, err := io.CopyN(conn, pack, size)
		if err != nil {
			_ = conn.Close()
		}

		written <- err
	}()

	r, err := readReply(bufio.NewReader(conn))
	if err != nil {
		_ = conn.Close()

		if werr := <-written; werr != nil && errors.Is(err, ErrUnknown) {
			return Started{}, fmt.Errorf("guestbrowser: the pack was not sent whole: %w", werr)
		}

		return Started{}, err
	}

	if err := <-written; err != nil {
		return Started{}, err
	}

	if r.State != StateRunning || r.Product != id.withDefaults().product() || !launchShape.MatchString(r.Launch) ||
		r.Profile != 0 {
		return Started{}, ErrUnknown
	}

	return Started{Product: r.Product, Launch: r.Launch}, nil
}

// Stop asks the engine on conn to stop launch's browser, and when save to write its
// packed profile to w; it answers with the pack's size, which is zero without a save.
// What w was written is a pack only when Stop returns nil: one that arrived whole, with
// nothing after it. On an error the caller discards it.
func Stop(ctx context.Context, conn net.Conn, launch string, save bool, w io.Writer) (int64, error) {
	unbind := bound(ctx, conn, requestBound+stopBound+transferBound)
	defer unbind()

	if !launchShape.MatchString(launch) {
		return 0, ErrRequestInvalid
	}

	if err := sendRequest(conn, controlRequest{Op: opStop, Save: save, Launch: launch}); err != nil {
		return 0, err
	}

	br := bufio.NewReader(conn)

	r, err := readReply(br)
	if err != nil {
		return 0, err
	}

	if r.State != StateIdle || r.Product != "" || r.Launch != "" || (!save && r.Profile != 0) || (save && r.Profile == 0) {
		return 0, ErrUnknown
	}

	if r.Profile == 0 {
		return 0, nil
	}

	n, err := io.CopyN(w, br, r.Profile)
	if err != nil {
		return n, fmt.Errorf("%w: the saved profile did not arrive whole", ErrUnknown)
	}

	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		return n, fmt.Errorf("%w: the saved profile did not end where it said", ErrUnknown)
	}

	return n, nil
}

// Status asks the engine on conn what it is doing.
func Status(ctx context.Context, conn net.Conn) (Report, error) {
	unbind := bound(ctx, conn, requestBound)
	defer unbind()

	if err := sendRequest(conn, controlRequest{Op: opStatus}); err != nil {
		return Report{}, err
	}

	r, err := readReply(bufio.NewReader(conn))
	if err != nil {
		return Report{}, err
	}

	if r.Product != "" || r.Profile != 0 || (r.State == StateIdle) != (r.Launch == "") {
		return Report{}, ErrUnknown
	}

	return Report{State: r.State, Launch: r.Launch}, nil
}
