package efstunnel

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// A NODE'S PROOF THAT IT REACHES ITS EFS HOMES (#1184): for every mount target, a
// connection made as a guest's would be, over TLS under the tunnel's credential, and one
// NFS NULL call answered. NULL ASKS NOTHING OF THE CREDENTIAL ITSELF: an NFS server
// answers it before any operation is authorised, so a target that answers proves the node
// reaches it, that its TLS ends at Amazon under the file system's name, and that EFS took
// the client certificate's handshake; whether EFS also refuses NULL under a credential
// for another access point is measured, not assumed, and until it is a proof says
// "reached over TLS" and no more.

// Why a probe of one target failed, a closed set: nothing a target or the network wrote
// is ever passed on.
const (
	// ProbeUnreachable is a target no TCP connection reached.
	ProbeUnreachable = "unreachable"
	// ProbeTLS is a target whose TLS handshake failed, its chain or its name refused or
	// the client certificate not taken.
	ProbeTLS = "tls"
	// ProbeRefused is a target that answered the NULL call with anything but success, or
	// closed the connection instead.
	ProbeRefused = "refused"
	// ProbeTimeout is a target that did not finish within the probe's bound.
	ProbeTimeout = "timeout"
)

// ProbeResult is what one mount target answered.
type ProbeResult struct {
	Target netip.Addr
	// Reason is empty for a target that answered the NULL call with success, and one of
	// the Probe* reasons otherwise.
	Reason string
}

// probeBound bounds a whole probe, every target at once: a node answers its plane's
// command within it whatever the network does.
const probeBound = 15 * time.Second

// Probe asks every mount target the tunnel holds, at once and within one bound, for an
// NFS NULL call over a connection made as a guest's would be, and answers each target's
// outcome in the targets' order. The tunnel needs no listener for it, and is left as it
// was.
func (t *Tunnel) Probe(ctx context.Context) ([]ProbeResult, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()

		return nil, ErrClosed
	}

	id, targets := t.id, slices.Clone(t.targets)
	t.mu.Unlock()

	// THE TLS A GUEST'S CONNECTION IS MADE WITH, and within the same bound per target.
	conf, err := t.clientConfig(id)
	if err != nil {
		return nil, err
	}

	bounded, cancel := context.WithTimeout(ctx, t.probeBound)
	defer cancel()

	out := make([]ProbeResult, len(targets))

	var wg sync.WaitGroup

	for i, target := range targets {
		wg.Go(func() {
			out[i] = ProbeResult{Target: target, Reason: t.probeOne(bounded, target, conf)}
		})
	}

	wg.Wait()

	// A PROBE ITS CALLER GAVE UP ON IS NO OBSERVATION: what ran out were the caller's, not
	// the targets', and its timeouts would replace an answer that was.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

// probeOne is one target's outcome: "" for a NULL call answered with success.
func (t *Tunnel) probeOne(ctx context.Context, target netip.Addr, conf *tls.Config) string {
	// A GUEST'S CONNECTION IS GIVEN dialBound TO CONNECT AND SHAKE HANDS, and a target that
	// takes longer is one its tunnel would pass over, so the probe's is no longer.
	dialCtx, cancel := context.WithTimeout(ctx, t.dialBound)
	defer cancel()

	// A CONNECTION NEVER MADE IS UNREACHABLE, however long it was tried for: a security group
	// that drops the SYN is the commonest way not to reach a target, and that is what an
	// operator is told. Only the probe's own bound passing makes it a timeout.
	raw, err := t.dial(dialCtx, "tcp", net.JoinHostPort(target.String(), fmt.Sprint(Port)))
	if err != nil {
		return timedOut(ctx, ProbeUnreachable)
	}
	defer raw.Close()

	// THE CONNECTION ENDS WITH THE PROBE'S BOUND, whatever it is waiting on.
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()

	conn := tls.Client(raw, conf)
	// A HANDSHAKE THAT NEVER ENDED IS A TIMEOUT, never a TLS failure: a target that took
	// the connection and said nothing proves nothing about its certificate.
	if err := conn.HandshakeContext(dialCtx); err != nil {
		return timedOut(dialCtx, ProbeTLS)
	}

	if err := nullCall(conn); err != nil {
		return timedOut(ctx, ProbeRefused)
	}

	return ""
}

// timedOut is ProbeTimeout once the probe's bound has passed, and reason otherwise.
func timedOut(ctx context.Context, reason string) string {
	if ctx.Err() != nil {
		return ProbeTimeout
	}

	return reason
}

// ONC RPC's numbers for an NFS 4 NULL call (RFC 5531, RFC 7530): a call, version 2 of the
// protocol, NFS's program and version 4, procedure 0, with no credential and no verifier.
const (
	rpcCall        = 0
	rpcReply       = 1
	rpcVersion     = 2
	nfsProgram     = 100003
	nfsVersion     = 4
	nfsNull        = 0
	msgAccepted    = 0
	acceptSuccess  = 0
	lastFragment   = 1 << 31
	maxReplyRecord = 1 << 10
)

// errNotAnswered is a NULL call not answered with success.
var errNotAnswered = errors.New("efstunnel: the NULL call was not answered with success")

// nullCall sends one NFS 4 NULL call over conn, framed as one record, and reads its reply,
// refusing anything but an accepted call answered with success for its own xid.
func nullCall(conn io.ReadWriter) error {
	var xidBytes [4]byte
	if _, err := rand.Read(xidBytes[:]); err != nil {
		return err
	}

	xid := binary.BigEndian.Uint32(xidBytes[:])

	call := []uint32{xid, rpcCall, rpcVersion, nfsProgram, nfsVersion, nfsNull, 0, 0, 0, 0}

	msg := make([]byte, 4+4*len(call))
	binary.BigEndian.PutUint32(msg[:4], lastFragment|uint32(4*len(call)))

	for i, w := range call {
		binary.BigEndian.PutUint32(msg[4+4*i:], w)
	}

	if _, err := conn.Write(msg); err != nil {
		return err
	}

	return readNullReply(conn, xid)
}

// readNullReply reads one record's reply to the call xid: one fragment, bounded, an
// accepted reply whose verifier it passes over and whose status is success, and nothing
// after it, since NULL's result is void.
//
// A REPLY IN SEVERAL FRAGMENTS IS REFUSED: one of 24 bytes is never split by a server,
// and refusing it fails a probe that might have reached, never passes one that did not.
func readNullReply(r io.Reader, xid uint32) error {
	var mark [4]byte
	if _, err := io.ReadFull(r, mark[:]); err != nil {
		return err
	}

	header := binary.BigEndian.Uint32(mark[:])
	size := header &^ lastFragment

	if header&lastFragment == 0 || size < 24 || size > maxReplyRecord || size%4 != 0 {
		return errNotAnswered
	}

	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return err
	}

	word := func(i int) uint32 { return binary.BigEndian.Uint32(body[4*i:]) }

	// xid, REPLY, MSG_ACCEPTED, the verifier's flavor and length, then accept_stat after it.
	if word(0) != xid || word(1) != rpcReply || word(2) != msgAccepted {
		return errNotAnswered
	}

	verifierLen := word(4)
	if verifierLen > 400 {
		return errNotAnswered
	}

	padded := (verifierLen + 3) &^ 3
	at := 20 + padded

	if uint32(len(body)) != at+4 || binary.BigEndian.Uint32(body[at:]) != acceptSuccess {
		return errNotAnswered
	}

	return nil
}
