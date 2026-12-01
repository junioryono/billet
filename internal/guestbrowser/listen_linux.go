//go:build linux

package guestbrowser

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

// A VSOCK LISTENER AS A net.Listener, so the engine's servers are written once against
// net and tested on any listener. net cannot adopt an AF_VSOCK socket itself, so the
// listening socket is a non-blocking *os.File in the runtime's poller: an accept waits
// for readability through its RawConn, and a Close of the listener ends a waiting
// accept. Each connection is a non-blocking *os.File too, so its deadlines and its
// Close end a read or a write in progress, as guestattach relies on.

// vsockAddr is a vsock address.
type vsockAddr struct {
	cid  uint32
	port uint32
}

func (a vsockAddr) Network() string { return "vsock" }

func (a vsockAddr) String() string {
	return strconv.FormatUint(uint64(a.cid), 10) + ":" + strconv.FormatUint(uint64(a.port), 10)
}

// vsockListener listens on one port.
type vsockListener struct {
	f      *os.File
	raw    syscall.RawConn
	addr   vsockAddr
	peer   uint32
	closed atomic.Bool
}

// ListenVsock listens on port for any CID and accepts only the host's connections: the
// node, through its VMM. A guest built with vsock's loopback transport could otherwise
// reach the node's ports from inside itself.
func ListenVsock(port uint32) (net.Listener, error) {
	return listenVsock(unix.VMADDR_CID_ANY, port, unix.VMADDR_CID_HOST)
}

// listenVsock listens on port at cid and accepts only connections from peer's CID.
func listenVsock(cid, port, peer uint32) (net.Listener, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("guestbrowser: open a vsock socket: %w", err)
	}

	if err := unix.Bind(fd, &unix.SockaddrVM{CID: cid, Port: port}); err != nil {
		_ = unix.Close(fd)

		return nil, fmt.Errorf("guestbrowser: bind vsock port %d: %w", port, err)
	}

	if err := unix.Listen(fd, maxControlConns+maxViewers); err != nil {
		_ = unix.Close(fd)

		return nil, fmt.Errorf("guestbrowser: listen on vsock port %d: %w", port, err)
	}

	f := os.NewFile(uintptr(fd), "vsock-listener")

	raw, err := f.SyscallConn()
	if err != nil {
		_ = f.Close()

		return nil, err
	}

	return &vsockListener{f: f, raw: raw, addr: vsockAddr{cid: cid, port: port}, peer: peer}, nil
}

func (l *vsockListener) Accept() (net.Conn, error) {
	for {
		var (
			nfd  int
			peer unix.Sockaddr
			aerr error
		)

		err := l.raw.Read(func(fd uintptr) bool {
			nfd, peer, aerr = unix.Accept4(int(fd), unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)

			return !errors.Is(aerr, unix.EAGAIN)
		})
		if err != nil {
			// A CLOSE ENDS A WAITING ACCEPT with the poller's own words for it, which are
			// not net's; the servers stop on net.ErrClosed alone.
			if l.closed.Load() {
				return nil, net.ErrClosed
			}

			return nil, err
		}

		if errors.Is(aerr, unix.EINTR) || errors.Is(aerr, unix.ECONNABORTED) {
			continue
		}

		if aerr != nil {
			return nil, aerr
		}

		// ONLY THE PEER THE LISTENER ADMITS, and one whose address is not a vsock one is
		// not that.
		vm, ok := peer.(*unix.SockaddrVM)
		if !ok || vm.CID != l.peer {
			_ = unix.Close(nfd)

			continue
		}

		return newVsockConn(nfd, l.addr, vsockAddr{cid: vm.CID, port: vm.Port}), nil
	}
}

func (l *vsockListener) Close() error {
	l.closed.Store(true)

	return l.f.Close()
}

func (l *vsockListener) Addr() net.Addr { return l.addr }

// vsockConn is one accepted connection.
type vsockConn struct {
	*os.File
	local, remote vsockAddr
}

func newVsockConn(fd int, local, remote vsockAddr) *vsockConn {
	return &vsockConn{File: os.NewFile(uintptr(fd), "vsock-connection"), local: local, remote: remote}
}

func (c *vsockConn) LocalAddr() net.Addr  { return c.local }
func (c *vsockConn) RemoteAddr() net.Addr { return c.remote }

// Read and Write answer an error as a socket's, a *net.OpError, never the *os.File's own
// *fs.PathError. net/http tells the read it wakes on purpose, by a deadline in the past,
// when a handler hijacks its connection, by a net.Error that times out, asserted on the
// error itself: a *fs.PathError is no net.Error, so the server took the wake for a client
// gone and cancelled the request, and the CDP proxy ended every WebSocket it had just
// upgraded (a real guest, ubuntu-01, 2026-12-01, #1022). An end of the stream stays io.EOF.
func (c *vsockConn) Read(p []byte) (int, error) {
	n, err := c.File.Read(p)

	return n, c.opError("read", err)
}

func (c *vsockConn) Write(p []byte) (int, error) {
	n, err := c.File.Write(p)

	return n, c.opError("write", err)
}

// opError is err as a socket's operation error, the file's path error unwrapped, or err
// itself when it is nil or the stream's end.
func (c *vsockConn) opError(op string, err error) error {
	if err == nil || errors.Is(err, io.EOF) {
		return err
	}

	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		err = pathErr.Err
	}

	return &net.OpError{Op: op, Net: c.local.Network(), Source: c.local, Addr: c.remote, Err: err}
}

// CloseWrite ends this side's writes and keeps its reads, which a relay passes on.
func (c *vsockConn) CloseWrite() error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}

	var serr error
	if err := raw.Control(func(fd uintptr) { serr = unix.Shutdown(int(fd), unix.SHUT_WR) }); err != nil {
		return err
	}

	return serr
}
