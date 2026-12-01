// Package relayterm is the terminal's end of a relayed session (ADR-032, ADR-017): a
// person's terminal raw while a session lasts, its window sent first and as it changes, what
// they type sent as data, and what the guest writes shown, until the shell's status arrives.
// `billet jobs attach` and `billet ws attach` both run it. WHAT IT SHOWS IS THE GUEST'S: nothing
// here reads a frame's bytes beyond its kind.
package relayterm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"golang.org/x/term"

	"github.com/junioryono/billet/internal/relay"
)

// ErrNoStatus is a session whose stream ended before the guest's shell said how it
// ended; what it wraps is how the stream ended, which a client reconnecting reads.
var ErrNoStatus = errors.New("the session ended without its shell's status; the VM may be gone")

// Run runs a session on this process's terminal when in is one: raw while it lasts, with the
// window sent first and again as it changes, and answers the shell's status.
func Run(ctx context.Context, in io.Reader, out io.Writer, stream io.ReadWriteCloser) (int, error) {
	tty, ok := in.(*os.File)
	if !ok {
		tty = nil
	}

	return Terminal(ctx, tty, in, out, stream)
}

// Terminal is Run with the terminal named apart from what is read: tty, when it is
// one, is made raw and its window sent, and in is what is typed, which a caller
// that reconnects reads through one reader of its own so that no keystroke goes to
// a session that ended.
func Terminal(ctx context.Context, tty *os.File, in io.Reader, out io.Writer, stream io.ReadWriteCloser,
) (int, error) {
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()

	var resizes chan [2]uint16

	if tty != nil && term.IsTerminal(int(tty.Fd())) {
		fd := int(tty.Fd())

		previous, err := term.MakeRaw(fd)
		if err != nil {
			return 0, fmt.Errorf("put this terminal in raw mode: %w", err)
		}
		// RESTORED ON EVERY PATH, or the shell this was run from is left with no echo.
		defer term.Restore(fd, previous) //nolint:errcheck // nothing can be done, and nothing to say it on

		resizes = make(chan [2]uint16, 1)

		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)

		send := func() {
			if cols, rows, err := term.GetSize(fd); err == nil {
				select {
				case resizes <- [2]uint16{uint16(rows), uint16(cols)}:
				default:
				}
			}
		}
		send()

		done := make(chan struct{})
		defer close(done)

		go func() {
			for {
				select {
				case <-winch:
					send()
				case <-done:
					return
				}
			}
		}()
	}

	return Session(stream, in, out, resizes)
}

// Session speaks the guest's frames: the first window, when there is one, before anything else,
// then what in holds and each later window go out, and what comes back goes to out, until the
// shell's status arrives. A STREAM THAT ENDS WITHOUT ONE IS AN ERROR, never a status of zero: the
// VM may have been destroyed under it.
func Session(stream io.ReadWriter, in io.Reader, out io.Writer, resizes <-chan [2]uint16) (int, error) {
	var writing sync.Mutex

	write := func(kind byte, payload []byte) error {
		writing.Lock()
		defer writing.Unlock()

		return relay.WriteFrame(stream, kind, payload)
	}

	// THE WINDOW FIRST, when one is known: the guest sizes its terminal before the first keystroke
	// reaches it (the attach contract agreed with #511).
	if resizes != nil {
		select {
		case size, open := <-resizes:
			if open {
				if err := write(relay.KindResize, relay.ResizePayload(size[0], size[1])); err != nil {
					return 0, err
				}
			}
		default:
		}
	}

	// NEITHER IS WAITED FOR: a read of a terminal cannot be interrupted, and the process ends
	// when the session does.
	go func() {
		buf := make([]byte, 4096)

		for {
			n, err := in.Read(buf)
			if n > 0 && write(relay.KindData, buf[:n]) != nil {
				return
			}

			if err != nil {
				return
			}
		}
	}()

	// THE WINDOW'S SENDER ENDS WITH THE SESSION: its channel outlives a session that
	// a reconnecting attach follows with another, and a sender left ranging over it
	// would take the next session's window.
	ended := make(chan struct{})
	defer close(ended)

	if resizes != nil {
		go func() {
			for {
				select {
				case <-ended:
					return
				case size, open := <-resizes:
					if !open || write(relay.KindResize, relay.ResizePayload(size[0], size[1])) != nil {
						return
					}
				}
			}
		}()
	}

	for {
		frame, err := relay.ReadFrame(stream)
		if err != nil {
			return 0, fmt.Errorf("%w: %w", ErrNoStatus, err)
		}

		switch frame.Kind {
		case relay.KindData:
			if _, err := out.Write(frame.Payload); err != nil {
				return 0, err
			}
		case relay.KindExit:
			return relay.ParseExit(frame.Payload)
		}
	}
}
