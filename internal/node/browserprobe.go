package node

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// probeSlack is how long beyond a probe's own bound the node waits for the engine's
// answer: the engine closes its page within its own bound, and its reply is a line.
const probeSlack = 15 * time.Second

// browserProbe asks a running session's engine whether its profile is signed in to a site
// (#1032), and answers what the engine found. An engine older than the probe is answered
// unknown, not offered, which no asking again changes; anything else that could not be
// asked is an error, which the plane reads as a probe that could not be run.
func (r *Runner) browserProbe(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	if cmd.Browser == nil || cmd.Browser.Probe == nil {
		return errors.New("a browser session's probe names no session or no probe")
	}

	w := cmd.Browser.Probe

	// A PROBE WHOSE BOUND PASSED WHILE IT WAITED behind the node's other commands is not
	// run: its plane has moved on, and it would hold the loop for nothing.
	if w.Within < 0 {
		return errors.New("the probe's bound passed while it waited to run")
	}

	p := guestbrowser.Probe{URL: w.URL, SignedIn: w.SignedIn, SignedOut: w.SignedOut,
		Within: time.Duration(w.Within) * time.Millisecond}

	if err := guestbrowser.CheckProbe(p); err != nil {
		return err
	}

	host, err := capability[provider.BrowserHost](r.provider, "run a browser session")
	if err != nil {
		return err
	}

	session := cmd.Browser.Session

	ctx, cancel := context.WithTimeout(ctx, p.Within+probeSlack)
	defer cancel()

	launch, err := r.launchOf(ctx, host, cmd.Compute, name, session, cmd.Browser.Launch)
	if err != nil {
		return err
	}

	answer, err := engineCall(ctx, host, name, session, func(conn net.Conn) (guestbrowser.ProbeAnswer, error) {
		return guestbrowser.ProbeOn(ctx, conn, launch, p)
	})

	switch {
	case errors.Is(err, guestbrowser.ErrEngineTooOld):
		// AN ENGINE OLDER THAN THE PROBE never answers one: unknown, and said why, so its
		// keep-alive stops asking rather than spending a session on every slot.
		out.Probed = &nodeapi.BrowserProbed{Answer: string(guestbrowser.ProbeUnknown), Reason: nodeapi.ProbeNotOffered}

		return nil
	case err != nil:
		return fmt.Errorf("probe the browser of session %s: %w", session, err)
	}

	out.Probed = &nodeapi.BrowserProbed{Answer: string(answer.Result), Reason: string(answer.Reason)}

	return nil
}
