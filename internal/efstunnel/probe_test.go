package efstunnel

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// nullAnswer reads one NULL call and answers it as told: accepted with stat (0 success),
// for the call's own xid unless otherXID, or denied when denied.
func nullAnswer(stat uint32, denied, otherXID bool) func(c net.Conn) {
	return func(c net.Conn) {
		var mark [4]byte
		if _, err := io.ReadFull(c, mark[:]); err != nil {
			return
		}

		body := make([]byte, binary.BigEndian.Uint32(mark[:])&^lastFragment)
		if _, err := io.ReadFull(c, body); err != nil {
			return
		}

		xid := binary.BigEndian.Uint32(body)
		if otherXID {
			xid++
		}

		reply := []uint32{xid, rpcReply, msgAccepted, 0, 0, stat}
		if denied {
			reply = []uint32{xid, rpcReply, 1, 0, 0, 0}
		}

		out := make([]byte, 4+4*len(reply))
		binary.BigEndian.PutUint32(out, lastFragment|uint32(4*len(reply)))

		for i, w := range reply {
			binary.BigEndian.PutUint32(out[4+4*i:], w)
		}

		_, _ = c.Write(out) //nolint:errcheck // the probe's read of it is the assertion
	}
}

// probeTunnel is a tunnel to m, dialling it at every target it names.
func probeTunnel(t *testing.T, m *mountTarget, targets ...netip.Addr) *Tunnel {
	t.Helper()

	var d net.Dialer

	tun, err := New(identity(), targets, WithRoots(m.roots),
		WithDialer(func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, m.ln.Addr().String())
		}))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = tun.Close() })

	return tun
}

// A TARGET THAT ANSWERS THE NULL CALL WITH SUCCESS OVER THE TUNNEL'S TLS IS REACHED, and
// each way it may not is its own closed reason.
func TestAProbeSaysWhatEachTargetAnswered(t *testing.T) {
	t.Parallel()

	target := netip.MustParseAddr("10.2.1.10")

	for name, c := range map[string]struct {
		answer func(net.Conn)
		want   string
	}{
		"answered":           {nullAnswer(acceptSuccess, false, false), ""},
		"answered otherwise": {nullAnswer(1, false, false), ProbeRefused},
		"denied":             {nullAnswer(0, true, false), ProbeRefused},
		"another call's xid": {nullAnswer(acceptSuccess, false, true), ProbeRefused},
		"closed unanswered":  {func(net.Conn) {}, ProbeRefused},
	} {
		m := newMountTargetAnswering(t, identity().ServerName(), c.answer)

		got, err := probeTunnel(t, m, target).Probe(t.Context())
		if err != nil {
			t.Fatalf("%s: Probe: %v", name, err)
		}

		if len(got) != 1 || got[0].Target != target || got[0].Reason != c.want {
			t.Errorf("%s: the probe answered %+v, want %s's reason %q", name, got, target, c.want)
		}
	}
}

// A TARGET NO CONNECTION REACHES IS UNREACHABLE, ONE WHOSE TLS FAILS IS TLS, AND ONE THAT
// ANSWERS NOTHING IN THE PROBE'S BOUND TIMES OUT; every target is asked at once.
func TestAProbeTellsAnUnreachableTargetFromATLSFailure(t *testing.T) {
	t.Parallel()

	m := newMountTargetAnswering(t, "fs-0.efs.us-west-2.amazonaws.com", nullAnswer(acceptSuccess, false, false))

	refusing := listenTest(t)
	addr := refusing.Addr().String()
	_ = refusing.Close()

	var d net.Dialer

	unreachable, tlsFails := netip.MustParseAddr("10.2.1.10"), netip.MustParseAddr("10.2.1.11")

	tun, err := New(identity(), []netip.Addr{unreachable, tlsFails}, WithRoots(m.roots),
		WithDialer(func(ctx context.Context, network, to string) (net.Conn, error) {
			if to == net.JoinHostPort(unreachable.String(), "2049") {
				return d.DialContext(ctx, network, addr)
			}

			// A TARGET WHOSE NAME IS ANOTHER FILE SYSTEM'S: the handshake refuses it.
			return d.DialContext(ctx, network, m.ln.Addr().String())
		}))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = tun.Close() })

	got, err := tun.Probe(t.Context())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}

	if len(got) != 2 || got[0].Reason != ProbeUnreachable || got[1].Reason != ProbeTLS {
		t.Errorf("the probe answered %+v, want %s unreachable and %s refused at TLS", got, unreachable, tlsFails)
	}

	// A TARGET THAT HOLDS THE CONNECTION AND ANSWERS NOTHING times out, within the bound.
	silent := newMountTargetAnswering(t, identity().ServerName(), func(c net.Conn) {
		_, _ = io.Copy(io.Discard, c) //nolint:errcheck // silent until the probe gives up
	})

	quiet := probeTunnel(t, silent, unreachable)
	quiet.probeBound = time.Second

	began := time.Now()

	got, err = quiet.Probe(t.Context())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}

	if len(got) != 1 || got[0].Reason != ProbeTimeout || time.Since(began) > probeBound {
		t.Errorf("a silent target answered %+v after %s, want a timeout within the bound", got, time.Since(began))
	}
}

// WITHIN THE PROBE'S BOUND, A TARGET GIVEN ITS DIAL BOUND IS TOLD APART BY WHERE IT STOPPED:
// a connection never made is unreachable however long it was tried, as a security group
// that drops the SYN leaves it, and one taken but never shaken hands on is a timeout, never
// a TLS failure, since its silence says nothing about its certificate.
func TestATargetThatRanOutOfItsDialBoundSaysWhereItStopped(t *testing.T) {
	t.Parallel()

	m := newMountTargetAnswering(t, identity().ServerName(), nullAnswer(acceptSuccess, false, false))

	mute := listenTest(t)

	var (
		mu       sync.Mutex
		accepted []net.Conn
	)

	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()

		for _, c := range accepted {
			_ = c.Close()
		}
	})

	go func() {
		for {
			c, err := mute.Accept()
			if err != nil {
				return
			}

			mu.Lock()
			accepted = append(accepted, c)
			mu.Unlock()
		}
	}()

	var d net.Dialer

	dropped, silent := netip.MustParseAddr("10.2.1.10"), netip.MustParseAddr("10.2.1.11")

	tun, err := New(identity(), []netip.Addr{dropped, silent}, WithRoots(m.roots),
		WithDialer(func(ctx context.Context, network, to string) (net.Conn, error) {
			if to == net.JoinHostPort(dropped.String(), "2049") {
				// A SYN NOTHING ANSWERS: the dial waits until it is given up.
				<-ctx.Done()

				return nil, ctx.Err()
			}

			return d.DialContext(ctx, network, mute.Addr().String())
		}))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = tun.Close() })

	tun.dialBound = 200 * time.Millisecond

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	got, err := tun.Probe(ctx)
	if err != nil || len(got) != 2 || got[0].Reason != ProbeUnreachable || got[1].Reason != ProbeTimeout {
		t.Errorf("the probe answered %+v (%v), want %s unreachable and %s timed out", got, err, dropped, silent)
	}
}

// A PROBE ITS CALLER GAVE UP ON ANSWERS NOTHING: its timeouts would be the caller's, and
// would replace an answer that was the targets'.
func TestAProbeItsCallerGaveUpOnAnswersNothing(t *testing.T) {
	t.Parallel()

	silent := newMountTargetAnswering(t, identity().ServerName(), func(c net.Conn) {
		_, _ = io.Copy(io.Discard, c) //nolint:errcheck // silent until the probe gives up
	})

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	if got, err := probeTunnel(t, silent, netip.MustParseAddr("10.2.1.10")).Probe(ctx); err == nil {
		t.Errorf("a probe its caller gave up on answered %+v", got)
	}
}

// A CLOSED TUNNEL PROBES NOTHING.
func TestAClosedTunnelProbesNothing(t *testing.T) {
	t.Parallel()

	m := newMountTargetAnswering(t, identity().ServerName(), nullAnswer(acceptSuccess, false, false))
	tun := probeTunnel(t, m, netip.MustParseAddr("10.2.1.10"))

	if err := tun.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := tun.Probe(t.Context()); err == nil {
		t.Error("a closed tunnel probed")
	}
}

// THE NULL CALL IS ONC RPC'S, as RFC 5531 frames it for NFS 4: one last fragment of ten
// words, a CALL of version 2 to program 100003 version 4 procedure 0, with no credential
// and no verifier.
// A NULL REPLY IS SUCCESS ONLY AS ONE WHOLE RECORD ENDING AT ITS STATUS: its verifier is
// passed over, padded to a word, and anything after the status, a record in several
// fragments or another xid is not an answer.
func TestANullReplyIsReadExactly(t *testing.T) {
	t.Parallel()

	const xid = 7

	record := func(last bool, words ...uint32) []byte {
		out := make([]byte, 4+4*len(words))

		mark := uint32(4 * len(words))
		if last {
			mark |= lastFragment
		}

		binary.BigEndian.PutUint32(out, mark)

		for i, w := range words {
			binary.BigEndian.PutUint32(out[4+4*i:], w)
		}

		return out
	}

	for name, c := range map[string]struct {
		reply []byte
		ok    bool
	}{
		"success":                 {record(true, xid, rpcReply, msgAccepted, 0, 0, acceptSuccess), true},
		"a verifier of 5 bytes":   {record(true, xid, rpcReply, msgAccepted, 1, 5, 0xffffffff, 0xff000000, acceptSuccess), true},
		"a word after the status": {record(true, xid, rpcReply, msgAccepted, 0, 0, acceptSuccess, 0), false},
		"another status":          {record(true, xid, rpcReply, msgAccepted, 0, 0, 2), false},
		"another xid":             {record(true, xid+1, rpcReply, msgAccepted, 0, 0, acceptSuccess), false},
		"a first fragment":        {record(false, xid, rpcReply, msgAccepted, 0, 0, acceptSuccess), false},
		"a call, not a reply":     {record(true, xid, rpcCall, msgAccepted, 0, 0, acceptSuccess), false},
	} {
		if err := readNullReply(bytes.NewReader(c.reply), xid); (err == nil) != c.ok {
			t.Errorf("%s: read as %v, want success %v", name, err, c.ok)
		}
	}
}

func TestTheNullCallIsNFS4s(t *testing.T) {
	t.Parallel()

	var sent bytes.Buffer

	rw := struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(nil), &sent}

	_ = nullCall(rw) //nolint:errcheck // no reply is written, so it fails; what it sent is the assertion

	got := sent.Bytes()
	if len(got) != 44 {
		t.Fatalf("the call is %d bytes, want 44", len(got))
	}

	want := []uint32{lastFragment | 40, 0, rpcCall, rpcVersion, nfsProgram, nfsVersion, nfsNull, 0, 0, 0, 0}
	for i, w := range want {
		if i == 1 {
			continue
		}

		if g := binary.BigEndian.Uint32(got[4*i:]); g != w {
			t.Errorf("word %d is %d, want %d", i, g, w)
		}
	}
}
