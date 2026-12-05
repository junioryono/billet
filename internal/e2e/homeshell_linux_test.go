//go:build linux

package e2e

import (
	"net"
	"regexp"
	"testing"

	"github.com/junioryono/billet/internal/relay"
)

// A COMMAND TYPED INTO A GUEST'S TERMINAL ENDS ONLY AT ITS OWN END MARKER, never at the
// terminal's echo of the typed line, even where the guest's line editor wraps that echo at the
// marker's `$?` (#1339's second real run: `$\r$?`), and its status is read whole when it
// arrives split across frames. The guest here is a scripted end of a pipe speaking the relay's
// frames as a real one did.
func TestATypedCommandEndsAtItsOwnMarkerNotTheWrappedEcho(t *testing.T) {
	t.Parallel()

	ours, guest := net.Pipe()

	t.Cleanup(func() {
		_ = ours.Close()
		_ = guest.Close()
	})

	typed := regexp.MustCompile(`^echo (BEGIN-[0-9a-f]{12}); \( true \) 2>&1; echo (END-[0-9a-f]{12}) \$\?\n$`)

	guestDone := make(chan error, 1)

	go func() {
		f, err := relay.ReadFrame(guest)
		if err != nil {
			guestDone <- err
			return
		}

		m := typed.FindStringSubmatch(string(f.Payload))
		if m == nil {
			guestDone <- &unexpectedLine{string(f.Payload)}
			return
		}

		begin, end := m[1], m[2]

		for _, frame := range []string{
			// The echo, wrapped by the line editor right at the marker's `$?`.
			"\x1b[?2004hrunner@guest:~$ echo " + begin + "; ( true ) 2>&1; echo " + end + " $\r$?\r\n\x1b[?2004l\r",
			begin + "\r\nhello\r\n",
			// The status split across two frames.
			end + " 12",
			"7\r\n",
		} {
			if err := relay.WriteFrame(guest, relay.KindData, []byte(frame)); err != nil {
				guestDone <- err
				return
			}
		}

		guestDone <- nil
	}()

	out, status, err := (&homeShell{stream: ours}).runErr("true")
	if err != nil {
		t.Fatalf("the command's read failed: %v", err)
	}

	if out != "hello" || status != "127" {
		t.Errorf("the command read output %q and status %q, want hello and 127", out, status)
	}

	if err := <-guestDone; err != nil {
		t.Fatalf("the scripted guest: %v", err)
	}
}

// unexpectedLine is a typed line the scripted guest did not expect.
type unexpectedLine struct{ line string }

func (u *unexpectedLine) Error() string { return "the typed line was " + u.line }
