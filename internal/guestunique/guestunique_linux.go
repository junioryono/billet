//go:build linux

package guestunique

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// fromRandom is crypto/rand's reader, which on Linux is getrandom: the kernel's RNG,
// reseeded by the time regenerate reads it.
var fromRandom io.Reader = rand.Reader

// New is the barrier for this guest, reading the kernel log's last record now, which
// is the point a reseed must come after: call it when the hold begins, in the golden,
// so a fork resumes holding the golden's point.
func New(logger *slog.Logger) (*Barrier, error) {
	b := &Barrier{
		root:     "/",
		log:      readKernelLog,
		now:      time.Now,
		since:    time.Since,
		setClock: setClock,
		hostname: os.Hostname,
		setHost:  func(name string) error { return unix.Sethostname([]byte(name)) },
		random:   fromRandom,
		output:   output,
		running:  func(ctx context.Context) ([]string, error) { return Units(ctx, "/") },
		kill:     kill,
		sleep:    time.Sleep,
		logger:   logger,
	}

	records, err := readKernelLog()
	if err != nil {
		return nil, fmt.Errorf("guestunique: read the kernel's log: %w", err)
	}

	if len(records) > 0 {
		b.heldSeq, b.held = records[len(records)-1].Seq, true
	}

	if err := b.Begin(); err != nil {
		return nil, err
	}

	return b, nil
}

// readKernelLog reads every record the kernel's log still holds, oldest first, from
// /dev/kmsg opened afresh, which starts at the oldest record kept: one record a read,
// a record overwritten while it was read skipped (EPIPE), and the end EAGAIN.
func readKernelLog() ([]Record, error) {
	fd, err := unix.Open("/dev/kmsg", unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)

	var records []Record

	buf := make([]byte, 8192)
	began := time.Now()

	for {
		// A LOG THAT DOES NOT END is not read to its end: every read counts, a record of
		// another facility's and an overwritten one among them, and so does what passed.
		if time.Since(began) > logReadBound {
			return records, errors.New("the kernel's log did not end")
		}

		n, err := unix.Read(fd, buf)

		switch {
		case errors.Is(err, unix.EAGAIN):
			return records, nil
		case errors.Is(err, unix.EPIPE), errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			return records, err
		}

		if r, ok := parseRecord(buf[:n]); ok {
			records = append(records, r)
		}
	}
}

// kill sends SIGKILL to pid through a descriptor that pins it, once same says the
// pinned process is the one found: a pid freed and reused between the finding and the
// kill is never signalled. One already gone is no error.
func kill(pid int, same func() bool) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}

	if err != nil {
		return err
	}
	defer unix.Close(fd)

	if !same() {
		return nil
	}

	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}

	return nil
}

// logReadBound bounds one read of the kernel's log, whose buffer is read in well under
// it: one written as fast as it is read would otherwise hold the barrier.
const logReadBound = 2 * time.Second

// setClock sets the wall clock.
func setClock(t time.Time) error {
	ts := unix.NsecToTimespec(t.UnixNano())

	return unix.ClockSettime(unix.CLOCK_REALTIME, &ts)
}

// output runs a command, bounded, and answers what it printed to its standard output,
// refusing unless it succeeds.
func output(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	var stdout, stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// A CHILD THAT KEPT ITS OUTPUT OPEN cannot hold Run past the kill.
	cmd.WaitDelay = 5 * time.Second

	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err,
			strings.TrimSpace(stderr.String()))
	}

	return stdout.String(), nil
}
