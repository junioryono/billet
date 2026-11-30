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

// streamer runs one rbd invocation reading its standard input from in and writing its
// standard output to out, either nil for none. A seam, as runner is, so a test can
// stand in for a command whose data is too large to hold.
type streamer func(ctx context.Context, bin string, args []string, in io.Reader, out io.Writer) error

// execStreamer runs rbd with in as its standard input and out as its standard output,
// and reports a failure the way execRunner does: what rbd said last, or the deadline as
// the deadline.
//
// A WRITE THAT FAILS ENDS THE COMMAND: exec copies the output through a pipe, and a
// copy that stops closes it, so rbd is ended by its next write rather than left to
// write on. What it then reports is the broken pipe, never the writer's reason, so a
// capped writer records its own refusal (cappedWriter.refused) for the caller to ask.
func execStreamer(ctx context.Context, bin string, args []string, in io.Reader, out io.Writer) error {
	cmd := rbdCommand(ctx, bin, args)
	stderr := &tailWriter{Limit: maxDiagnostic}
	cmd.Stderr = stderr

	if in != nil {
		cmd.Stdin = in
	}

	if out != nil {
		cmd.Stdout = out
	}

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
	// refused records that a write past the bound was refused, which the command's own
	// error (a broken pipe) does not say.
	refused bool
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > c.left {
		c.refused = true

		return 0, errOverBound
	}

	n, err := c.w.Write(p)
	c.left -= int64(n)
	c.written += int64(n)

	return n, err
}

// streamWithin runs rbd under bound reading in and writing out, either nil for none.
func (c *Client) streamWithin(
	ctx context.Context, bound time.Duration, in io.Reader, out io.Writer, command ...string,
) error {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	return c.stream(ctx, c.bin, append(c.identity(), command...), in, out)
}

// countingReader counts what is read through it.
type countingReader struct {
	r    io.Reader
	read int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)

	return n, err
}
