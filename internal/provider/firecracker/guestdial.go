package firecracker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/provider"
)

// The guest's vsock, as the VMM exposes it inside the jail. The node connects to the VMM's
// socket and asks for a port; nothing listens on any network, in the guest or here.
const (
	// guestVsockCID is the guest's context id, private to its VMM.
	guestVsockCID = 3
	// guestVsockSocket is the socket inside the jail, beside the API's.
	guestVsockSocket = "run/vsock.sock"
	// vsockHandshakeTimeout bounds asking the VMM for a port.
	vsockHandshakeTimeout = 5 * time.Second
	// vsockAnswerLimit bounds what is read of the VMM's answer, which a guest cannot
	// write but a VMM the guest has taken over could.
	vsockAnswerLimit = 64
)

// vsockPath is the socket a jail's VMM exposes its guest's vsock on, from the host.
func (j jail) vsockPath() string { return filepath.Join(j.root(), guestVsockSocket) }

var _ provider.GuestDialer = (*Provider)(nil)

// DialGuest connects to a port of a running guest over its vsock.
//
// WHOSE VMM ANSWERS IS CHECKED, for the reason newVMMAPIAs gives: the socket is in a jail the
// jailed account owns, and a VMM that has been taken over can replace it with a link to another
// lease's. A guest with nothing listening is provider.ErrNoGuestListener, which says nothing about
// whether the guest is there.
func (p *Provider) DialGuest(ctx context.Context, instance string, port int) (io.ReadWriteCloser, error) {
	j, err := p.jailOf(instance)
	if err != nil {
		return nil, err
	}

	res, err := resourcesOf(j)
	if err != nil {
		return nil, fmt.Errorf("firecracker: read what %s was allocated: %w", instance, err)
	}

	// THE SECRETS' RECEIVER IS THE PROVIDER'S OWN TO REACH (#1008), under the lease's lock
	// with the host's record checked (pushSecretsLocked): no stream a node relays for the
	// plane ever reaches it.
	if port == guestsecrets.Port {
		return nil, fmt.Errorf("firecracker: %s: port %d is the secrets' receiver, which no stream reaches", instance,
			port)
	}

	// AND THE CHECKOUT SERVICE IS REACHED ONLY THROUGH OpenCheckoutReport (#1039), which
	// asks for a report alone, and OpenAgentStart (#1462), which asks its owner's start of its
	// agent alone: a freeze is the provider's, held only by DestroySaved.
	if port == guestcheckout.Port {
		return nil, fmt.Errorf("firecracker: %s: port %d is the checkout service, which no stream reaches", instance,
			port)
	}

	// NOR THE CLONE'S STATUS SERVICE (#1150): what it says is the provider's to ask.
	if port == guestclone.Port {
		return nil, fmt.Errorf("firecracker: %s: port %d is %w", instance, port, errCloneStatusPort)
	}

	return p.dialJail(ctx, j, res, port)
}

// dialJail connects to port of j's guest over its vsock, for a caller that read res.
func (p *Provider) dialJail(ctx context.Context, j jail, res resources, port int) (io.ReadWriteCloser, error) {
	instance := j.id

	// A WORKSPACE'S FORK IS REACHED AT ITS HOLD ALONE until it is recorded proved unique
	// and released (#938): before then whatever listens in it is its golden's, resumed.
	if err := reachable(res, port); err != nil {
		return nil, fmt.Errorf("firecracker: %s: %w", instance, err)
	}

	var d net.Dialer

	conn, err := d.DialContext(ctx, "unix", j.vsockPath())
	if err != nil {
		return nil, fmt.Errorf("firecracker: reach %s's vsock: %w", instance, err)
	}

	stream, err := handshakeVsock(ctx, conn, res.UID, port)
	if err != nil {
		_ = conn.Close()

		return nil, fmt.Errorf("firecracker: %s: %w", instance, err)
	}

	return stream, nil
}

// reachable refuses a port of a workspace's fork other than its hold's until the fork
// is recorded proved unique and released. A guest that is no workspace's is not
// restored by a workspace's launch, and is reached as it was.
func reachable(res resources, port int) error {
	if res.Workspace == nil || port == guesthold.Port || (res.Released && res.Unique.proved()) {
		return nil
	}

	return fmt.Errorf("%w: a workspace's fork not yet recorded proved unique and released is reached at its "+
		"hold only", provider.ErrWorkspaceNotRunning)
}

// vsockStream is a vsock connection once its handshake is done: what the handshake's buffer
// already read, then the connection.
type vsockStream struct {
	*bufio.Reader
	net.Conn
}

// Read reads the buffer's bytes first.
func (s *vsockStream) Read(p []byte) (int, error) { return s.Reader.Read(p) }

// errVsockUnreadable is an answer from the VMM that is neither `OK <port>` nor a close:
// could-not-tell, never that nothing listens, and never quoted.
var errVsockUnreadable = errors.New("firecracker: the VMM's answer on the guest's vsock could not be read")

// errNoHalfClose is a connection under a vsock stream that cannot say it will send
// nothing more.
var errNoHalfClose = errors.New("firecracker: this vsock connection cannot be half-closed")

// CloseWrite says nothing more will be sent to the guest, as the Unix socket under the
// stream says it. THE EMBEDDED net.Conn HIDES IT, so a relay passing a half-close on would
// otherwise find no way to and leave a guest waiting for the end of what it reads.
func (s *vsockStream) CloseWrite() error {
	c, ok := s.Conn.(interface{ CloseWrite() error })
	if !ok {
		return errNoHalfClose
	}

	return c.CloseWrite()
}

// handshakeVsock asks the VMM on conn, which must be running as uid, for a port of its guest.
// ctx ending stops the asking at once, and the connection is then unusable; a stream it
// answers is ctx's no longer.
// Firecracker answers `OK <host port>` and otherwise closes, which is what a guest with nothing
// listening gets (documentation; no probe here reached that case, and either way it is not
// a stream).
func handshakeVsock(ctx context.Context, conn net.Conn, uid, port int) (io.ReadWriteCloser, error) {
	peer, err := peerUID(conn)
	if err != nil {
		return nil, fmt.Errorf("%w: tell whose VMM answers: %w", errVMMPeer, err)
	}

	if uid <= 0 || peer != uid {
		return nil, fmt.Errorf("%w: answered by uid %d, not the microVM's uid %d", errVMMPeer, peer, uid)
	}

	if err := conn.SetDeadline(time.Now().Add(vsockHandshakeTimeout)); err != nil {
		return nil, err
	}

	// A RESET OF THE STREAM WAITING FOR THIS ENDS THE WAIT, rather than leaving the socket
	// and the open's place held until the VMM answers: a deadline already past wakes the
	// read or the write in progress.
	stop := context.AfterFunc(ctx, func() {
		// A CONNECTION THAT CANNOT TAKE THE DEADLINE IS CLOSED, which ends the wait too.
		if err := conn.SetDeadline(time.Unix(1, 0)); err != nil {
			_ = conn.Close()
		}
	})

	// A WAIT ctx ENDED IS ctx's ANSWER, not the deadline's, and says nothing of the guest.
	// ctx IS READ AFTER stop, not from stop's answer: a cancel can be seen on ctx before
	// it reaches the function stop would have kept from running.
	failed := func(err error) (io.ReadWriteCloser, error) {
		stop()

		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		return nil, err
	}

	if _, err := io.WriteString(conn, "CONNECT "+strconv.Itoa(port)+"\n"); err != nil {
		return failed(err)
	}

	reader := bufio.NewReaderSize(conn, 4096)

	line, err := readVsockAnswer(reader)
	if err != nil {
		return failed(err)
	}

	if !vsockAccepted(line) {
		return failed(errVsockUnreadable)
	}

	// HANDED OVER ONLY IF ctx DID NOT END, read after stop: once stop answers false the
	// deadline was, or is being, set past, and a ctx ended before then is given up too.
	if !stop() || ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}

	return &vsockStream{Reader: reader, Conn: conn}, nil
}

// vsockAccepted says line is Firecracker's acceptance, `OK ` and the host side's port.
func vsockAccepted(line string) bool {
	port, ok := strings.CutPrefix(line, "OK ")
	if !ok {
		return false
	}

	n, err := strconv.ParseUint(port, 10, 32)

	return err == nil && n > 0
}

// readVsockAnswer reads one bounded line. It does not quote what it read: a VMM that has been taken
// over can answer anything. THE VMM CLOSING BEFORE IT SAID ANYTHING IS ITS ANSWER, that nothing
// listens. A partial line, a line past the bound, and a read that failed any other way, a deadline
// among them, say nothing of the guest and are not that answer.
func readVsockAnswer(r *bufio.Reader) (string, error) {
	var b strings.Builder

	for b.Len() < vsockAnswerLimit {
		c, err := r.ReadByte()
		if errors.Is(err, io.EOF) && b.Len() == 0 {
			return "", provider.ErrNoGuestListener
		}

		if errors.Is(err, io.EOF) {
			return "", errVsockUnreadable
		}

		if err != nil {
			return "", fmt.Errorf("read the VMM's answer on the guest's vsock: %w", err)
		}

		if c == '\n' {
			return b.String(), nil
		}

		b.WriteByte(c)
	}

	return "", errVsockUnreadable
}
