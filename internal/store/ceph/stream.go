package ceph

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"time"
)

// streamer runs one rbd invocation with its standard output written to w. A seam, as
// runner is, so a test can stand in for a command whose output is too large to hold.
type streamer func(ctx context.Context, bin string, args []string, w io.Writer) error

// execStreamer runs rbd writing its standard output to w, and reports a failure the
// way execRunner does: what rbd said last, or the deadline as the deadline.
//
// A WRITE THAT FAILS ENDS THE COMMAND: exec copies the output through a pipe, and a
// copy that stops closes it, so rbd is ended by its next write rather than left to
// write on (a capped writer's refusal reaches the caller as the command's error).
func execStreamer(ctx context.Context, bin string, args []string, w io.Writer) error {
	cmd := rbdCommand(ctx, bin, args)
	stderr := &tailWriter{Limit: maxDiagnostic}
	cmd.Stderr = stderr
	cmd.Stdout = w

	err := cmd.Run()
	if err == nil {
		return nil
	}

	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() >= 0 {
		if msg := stderr.String(); msg != "" {
			return fmt.Errorf("%w: %s", err, lastLine(msg))
		}

		return err
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%s did not answer: %w", filepath.Base(bin), ctxErr)
	}

	if msg := stderr.String(); msg != "" {
		return fmt.Errorf("%w: %s", err, lastLine(msg))
	}

	return err
}

// errOverBound is a stream that wrote more than it was allowed.
var errOverBound = errors.New("the stream is larger than its bound")

// cappedWriter passes at most left bytes to w and refuses the write that would pass
// more, so whoever sizes a copy decides how much of it is ever written.
type cappedWriter struct {
	w       io.Writer
	left    int64
	written int64
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > c.left {
		return 0, errOverBound
	}

	n, err := c.w.Write(p)
	c.left -= int64(n)
	c.written += int64(n)

	return n, err
}

// streamWithin runs rbd under bound with its standard output written to w.
func (c *Client) streamWithin(ctx context.Context, bound time.Duration, w io.Writer, command ...string) error {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	return c.stream(ctx, c.bin, append(c.identity(), command...), w)
}
