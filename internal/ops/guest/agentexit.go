package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/regularfile"
)

// agentExit is how the agent's own command ended, as `billet guest agent exec`, which ran
// it, records it (#1391): its exit code, or the signal that ended it, and whether the
// command running it was itself told to stop. It is the workspace's account's word, as the
// hooks' record is, and decides nothing but whether the guest's supervisor starts that
// account's own agent again, within the limit root keeps.
type agentExit struct {
	Attempt string    `json:"attempt"`
	Code    int       `json:"code"`
	Signal  int       `json:"signal"`
	Stopped bool      `json:"stopped"`
	At      time.Time `json:"at"`
}

// exitMembers are an exit record's members, as its writer spells them.
var exitMembers = map[string]bool{"attempt": true, "code": true, "signal": true, "stopped": true, "at": true}

// maxExitRecord bounds an exit record as it is read: five short members.
const maxExitRecord = 512

// exitName is the name the agent's command records how it ended under, one file an attempt,
// in the agent's state directory beside its hooks' record.
func exitName(attempt string) string { return "exit." + attempt + ".json" }

// stopSignals are the signals that tell the agent to stop rather than end it unexpectedly: a
// terminate (a unit's stop, a settle's kill), a hang-up (its tmux pane or server closed) and
// an interrupt. MEASURED on Claude Code 2.1.331, 2026-12-04: it catches a terminate and a
// hang-up and exits 143 and 129, 128 and the signal's number, rather than dying of them, and
// exits 0 on an interrupt, /exit, and a double Ctrl-C or Ctrl-D. And this command, running it in a
// tmux 3.4 pane as a workspace's does, recorded code 0 for /exit, 143 and stopped for a terminate
// to the pane's process group (passed on once, by the group), 0 and stopped for `tmux kill-server`,
// and signal 9 for a SIGKILL of the agent, its terminal drawn whole (measured the same day).
var stopSignals = map[syscall.Signal]bool{syscall.SIGTERM: true, syscall.SIGHUP: true, syscall.SIGINT: true,
	syscall.SIGQUIT: true}

// how is the record's end in the agent-state answer's words: told to stop, or an end by a
// stop signal or by the status a stop signal's handler exits with, is stopped; status 0 is
// deliberate; anything else crashed.
func (e agentExit) how() string {
	switch {
	case e.Stopped || stopSignals[syscall.Signal(e.Signal)]:
		return guestagentstate.ExitStopped
	case e.Signal != 0:
		return guestagentstate.ExitCrashed
	case e.Code == 0:
		return guestagentstate.ExitDeliberate
	case e.Code > 128 && stopSignals[syscall.Signal(e.Code-128)]:
		return guestagentstate.ExitStopped
	default:
		return guestagentstate.ExitCrashed
	}
}

// check refuses a record its writer would not make: an attempt that is not one, a code
// outside 0 to 255, a signal outside 1 to 64, or both a code and a signal.
func (e agentExit) check() error {
	switch {
	case !attemptRe.MatchString(e.Attempt):
		return errors.New("an exit record's attempt is not one")
	case e.Code < 0 || e.Code > 255 || e.Signal < 0 || e.Signal > 64 || (e.Code != 0 && e.Signal != 0):
		return errors.New("an exit record's code or signal is not one")
	}

	return nil
}

// writeAgentExit records e in dir, whole, as the agent's account: the account's own file.
func writeAgentExit(dir string, e agentExit) error {
	if err := e.check(); err != nil {
		return err
	}

	out, err := json.Marshal(e)
	if err != nil {
		return err
	}

	_, err = durablefile.Installer{}.Install(dir, exitName(e.Attempt), 0o600, func(w io.Writer) error {
		_, err := w.Write(append(out, '\n'))

		return err
	})

	return err
}

// readAgentExit is the exit record attempt's command left in dir: a regular file reached
// without following a link (the directory is the account's), of at most maxExitRecord bytes,
// exactly one record of its members, each once, that check accepts and that names attempt.
// os.ErrNotExist when there is none; its words never quote the record.
func readAgentExit(dir, attempt string) (agentExit, error) {
	f, _, err := regularfile.Open(filepath.Join(dir, exitName(attempt)), regularfile.Options{NoFollow: true})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return agentExit{}, os.ErrNotExist
		}

		return agentExit{}, fmt.Errorf("open the agent's exit record: %w", err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxExitRecord+1))
	if err != nil || len(raw) > maxExitRecord {
		return agentExit{}, errors.New("the agent's exit record could not be read whole")
	}

	var e agentExit
	if !decodeExact(raw, exitMembers, &e) || e.check() != nil || e.Attempt != attempt {
		return agentExit{}, errors.New("the agent's exit record is not one of its attempt")
	}

	return e, nil
}

// decodeExact decodes raw into v only when it is one JSON object naming exactly members,
// each once and spelled exactly, none null, and nothing after it but white space.
func decodeExact(raw []byte, members map[string]bool, v any) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))

	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}

	seen := map[string]bool{}

	for dec.More() {
		tok, err := dec.Token()

		key, ok := tok.(string)
		if err != nil || !ok || seen[key] || !members[key] {
			return false
		}

		seen[key] = true

		var value json.RawMessage
		if err := dec.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return false
		}
	}

	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') || len(seen) != len(members) {
		return false
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return false
	}

	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()

	return strict.Decode(v) == nil
}

// stopGrace is how long a stop sent to the agent's command waits before it is passed on to
// the agent: one sent to the whole of its unit or its tmux pane (a settle's, systemd's, tmux's)
// reaches the agent itself, and a second would cut short the last state it writes as it ends,
// which a settle waits on for a few seconds before its VM is stopped (#1316).
const stopGrace = 10 * time.Second

// killGrace is how long the agent is given to end once a stop was passed on to it before it is
// killed (#1462): a hung agent that ignores a terminate and a hang-up still ends, so an owner's
// restart of it and a settle's stop are never left waiting on it. This command is its parent,
// and kills only its own child, which it has not yet waited for.
const killGrace = 5 * time.Second

// runAgentChild runs argv as a child with envv and this process's standard streams, and
// waits for it: a signal on stop says it was told to stop, and is passed on to it once grace
// has passed with it still running, and the child is killed once kill has passed after that
// with it still running. It answers how the child ended, or an error when it could not be
// started or waited for.
func runAgentChild(ctx context.Context, argv, envv []string, stdin io.Reader, stdout, stderr io.Writer,
	stop <-chan os.Signal, grace, kill time.Duration,
) (agentExit, error) {
	// NO CONTEXT ENDS IT: the command line's ends on a terminate, which this command passes on
	// after its grace rather than killing the agent at once; the agent ends by its own choice or
	// a signal, and this command waits.
	//nolint:gosec // G204: the agent's own command, which its start built from fixed parts.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), argv[0], argv[1:]...)
	cmd.Env = envv
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr

	// A STOP THAT CAME BEFORE THE AGENT RAN STARTS NO AGENT: a settle's terminate to the whole
	// unit never reached it, and would leave it running past the settle. The command line's own
	// context ends on a terminate this command did not yet take as well.
	select {
	case <-stop:
		return agentExit{Stopped: true}, nil
	default:
		if ctx.Err() != nil {
			return agentExit{Stopped: true}, nil
		}
	}

	if err := cmd.Start(); err != nil {
		return agentExit{}, fmt.Errorf("start the agent: %w", err)
	}

	done := make(chan error, 1)

	go func() { done <- cmd.Wait() }()

	var (
		e       agentExit
		pending os.Signal
		forward <-chan time.Time
		timer   *time.Timer
		// killing fires kill after the first stop passed on, once.
		killing   <-chan time.Time
		killTimer *time.Timer
	)

	defer func() {
		if timer != nil {
			timer.Stop()
		}

		if killTimer != nil {
			killTimer.Stop()
		}
	}()

	// A STOP THAT CAME AS THE AGENT WAS STARTED may have reached this command alone, the agent
	// never: passed on at once, as is a terminate the command line took first, once.
	cancelled := ctx.Done()
	if ctx.Err() != nil {
		pending, cancelled = syscall.SIGTERM, nil
	}

	select {
	case sig := <-stop:
		pending = sig
	default:
	}

	if pending != nil {
		e.Stopped = true
		timer = time.NewTimer(0)
		forward = timer.C
	}

	// THE COMMAND LINE'S CONTEXT ENDS ON A TERMINATE IT TOOK BEFORE THIS COMMAND TOOK ITS OWN,
	// which the agent may never have been sent: passed on at once, once.
	for {
		select {
		case <-cancelled:
			cancelled = nil
			e.Stopped = true

			if pending == nil {
				pending = syscall.SIGTERM
				timer = time.NewTimer(0)
				forward = timer.C
			}
		case sig := <-stop:
			e.Stopped = true

			// PASSED ON ONCE ITS GRACE HAS PASSED, so a stop sent to this command alone still ends the
			// agent, and one sent to the whole group reaches the agent once.
			if pending == nil {
				timer = time.NewTimer(grace)
				forward = timer.C
			}

			pending = sig
		case <-forward:
			// AN AGENT THAT ENDED MEANWHILE is waited for below; nothing else could refuse it. A stop
			// after this one has a grace of its own.
			if err := cmd.Process.Signal(pending); err != nil && !errors.Is(err, os.ErrProcessDone) {
				_, _ = fmt.Fprintf(stderr, "a stop could not be passed on to the agent: %v\n", err)
			}

			forward, pending = nil, nil

			// KILLED IF IT IS STILL RUNNING once its own time to end has passed, counted once, from
			// the first stop passed on.
			if killTimer == nil {
				killTimer = time.NewTimer(kill)
				killing = killTimer.C
			}
		case <-killing:
			// THIS COMMAND'S OWN CHILD, NOT YET WAITED FOR, so its pid is still its own; one that
			// ended meanwhile is waited for below.
			killing = nil

			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				_, _ = fmt.Fprintf(stderr, "the agent could not be killed past its stop: %v\n", err)
			}
		case err := <-done:
			// A STATE ONLY FOR A CHILD THAT WAS WAITED FOR: an exit status of its own is no failure
			// of the wait.
			if cmd.ProcessState == nil {
				return agentExit{}, fmt.Errorf("wait for the agent: %w", err)
			}

			// A STOP THAT RACED THE AGENT'S END is still its stop: one sent to the whole group can
			// end the agent before this command is told, and so is the command line's.
			select {
			case <-stop:
				e.Stopped = true
			default:
				if ctx.Err() != nil {
					e.Stopped = true
				}
			}

			ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)

			switch {
			case !ok:
				return agentExit{}, errors.New("the agent's end is not one this platform describes")
			case ws.Signaled():
				e.Signal = int(ws.Signal())
			default:
				e.Code = ws.ExitStatus()
			}

			return e, nil
		}
	}
}
