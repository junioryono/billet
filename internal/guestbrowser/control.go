package guestbrowser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"sync"
	"time"
)

// THE CONTROL PROTOCOL, ON ControlPort, IS THE NODE'S ALONE. A connection carries one
// request and its reply. A request is one line of JSON, and a start's pack follows it,
// exactly as many bytes as the request says; a reply is one line of JSON, and a saved
// pack follows it the same way. The guest's lines are read to a bound, in a closed
// vocabulary, and nothing else in them is believed or quoted.

// State is what the engine is doing.
type State string

// The states. Exited is a browser that ended without being stopped: a crash, or Chrome
// closing itself, whose profile is not saved.
const (
	StateIdle     State = "idle"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateExited   State = "exited"
)

// Started is a start's answer: the product Chrome reported, which the engine has already
// held to the identity.
type Started struct {
	Product string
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
	// Stop ends the browser and, if save, packs its profile. A save asked of an engine
	// that already stopped with one answers that pack again, so a node that lost the
	// answer asks again and hears it.
	Stop(ctx context.Context, save bool) (*Saved, error)
	// Status is what the engine is doing now.
	Status() State
}

// The operations.
const (
	opStart  = "start"
	opStop   = "stop"
	opStatus = "status"
)

// The control protocol's bounds.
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
}

type controlReply struct {
	OK      bool   `json:"ok"`
	Error   Code   `json:"error,omitempty"`
	Field   string `json:"field,omitempty"`
	State   State  `json:"state,omitempty"`
	Product string `json:"product,omitempty"`
	Profile int64  `json:"profile,omitempty"`
}

// productShape is what a product may look like on the node's side.
var productShape = regexp.MustCompile(`^Chrome/\d{1,4}(\.\d{1,6}){3}$`)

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

// ServeControl answers the node on l until ctx ends, a few connections at a time, each
// one request. It closes l when it returns.
func ServeControl(ctx context.Context, l net.Listener, b Browsers, log *slog.Logger) error {
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	defer l.Close()

	slots := make(chan struct{}, maxControlConns)

	var conns sync.WaitGroup
	defer conns.Wait()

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

		conns.Go(func() {
			defer func() { <-slots }()
			defer conn.Close()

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
		reply = controlReply{OK: true, State: b.Status()}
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

func answerStart(ctx context.Context, conn net.Conn, br *bufio.Reader, req controlRequest, b Browsers,
	log *slog.Logger,
) controlReply {
	if req.Save || req.Profile < 0 {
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
		pack = io.LimitReader(br, req.Profile)
	}

	extend(conn, transferBound+startBound, log)

	started, err := b.Start(ctx, id, pack)
	if err != nil {
		log.Info("a start was refused", "code", string(firstCode(err)))

		return refused(err)
	}

	return controlReply{OK: true, State: StateRunning, Product: started.Product}
}

func answerStop(ctx context.Context, conn net.Conn, req controlRequest, b Browsers,
	log *slog.Logger,
) (controlReply, *Saved) {
	if len(req.Identity) != 0 || req.Profile != 0 {
		return refused(ErrRequestInvalid), nil
	}

	extend(conn, stopBound, log)

	saved, err := b.Stop(ctx, req.Save)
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

// bound ties conn to ctx: its deadline, and a close when ctx ends first.
func bound(ctx context.Context, conn net.Conn) func() bool {
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline) //nolint:errcheck // the close below still ends it
	}

	return context.AfterFunc(ctx, func() { _ = conn.Close() })
}

// readReply reads the guest's one reply line and holds it to the vocabulary: a refusal
// is its code's sentinel (with its field, when that is one of Fields), and anything the
// node cannot read is ErrUnknown. Nothing of what the guest wrote is quoted.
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
		if !known(r.Error) {
			return controlReply{}, ErrUnknown
		}

		e := &Error{Code: r.Error}
		if slices.Contains(Fields, r.Field) {
			e.Field = r.Field
		}

		return controlReply{}, e
	}

	if r.Error != "" || r.Field != "" || !slices.Contains([]State{StateIdle, StateStarting, StateRunning, StateExited}, r.State) ||
		(r.Product != "" && !productShape.MatchString(r.Product)) || r.Profile < 0 || r.Profile > MaxPack {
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
// first when pack is not nil, and answers with what Chrome reported. conn carries this
// one request.
func Start(ctx context.Context, conn net.Conn, id Identity, pack io.Reader, size int64) (Started, error) {
	unbind := bound(ctx, conn)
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
	// not the write it cut short.
	written := make(chan error, 1)

	go func() {
		if size == 0 {
			written <- nil

			return
		}

		_, err := io.CopyN(conn, pack, size)
		written <- err
	}()

	r, err := readReply(bufio.NewReader(conn))
	if err != nil {
		_ = conn.Close()
		<-written

		return Started{}, err
	}

	if err := <-written; err != nil {
		return Started{}, err
	}

	if r.State != StateRunning || r.Product == "" || r.Profile != 0 {
		return Started{}, ErrUnknown
	}

	return Started{Product: r.Product}, nil
}

// Stop asks the engine on conn to stop its browser, and when save to write its packed
// profile to w; it answers with the pack's size, which is zero without a save.
func Stop(ctx context.Context, conn net.Conn, save bool, w io.Writer) (int64, error) {
	unbind := bound(ctx, conn)
	defer unbind()

	if err := sendRequest(conn, controlRequest{Op: opStop, Save: save}); err != nil {
		return 0, err
	}

	br := bufio.NewReader(conn)

	r, err := readReply(br)
	if err != nil {
		return 0, err
	}

	if r.State != StateIdle || r.Product != "" || (!save && r.Profile != 0) || (save && r.Profile == 0) {
		return 0, ErrUnknown
	}

	if r.Profile == 0 {
		return 0, nil
	}

	n, err := io.CopyN(w, br, r.Profile)
	if err != nil {
		return n, fmt.Errorf("%w: the saved profile did not arrive whole", ErrUnknown)
	}

	return n, nil
}

// Status asks the engine on conn what it is doing.
func Status(ctx context.Context, conn net.Conn) (State, error) {
	unbind := bound(ctx, conn)
	defer unbind()

	if err := sendRequest(conn, controlRequest{Op: opStatus}); err != nil {
		return "", err
	}

	r, err := readReply(bufio.NewReader(conn))
	if err != nil {
		return "", err
	}

	if r.Product != "" || r.Profile != 0 {
		return "", ErrUnknown
	}

	return r.State, nil
}
