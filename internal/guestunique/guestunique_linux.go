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
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// commandBound bounds one command the barrier runs: a key generation or a service's
// restart, seconds each.
const commandBound = time.Minute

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
		run:      run,
		running:  runningServices,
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

	return b, nil
}

// readKernelLog reads every record the kernel's log still holds, oldest first.
//
// ONE RECORD A READ, from /dev/kmsg opened afresh, which starts at the oldest record
// kept: "PRIORITY,SEQUENCE,TIMESTAMP,FLAGS;MESSAGE", then lines of its own dictionary,
// which are not the message. A record overwritten while it was read is skipped (EPIPE),
// and the end is EAGAIN.
func readKernelLog() ([]Record, error) {
	fd, err := unix.Open("/dev/kmsg", unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)

	var records []Record

	buf := make([]byte, 8192)

	for {
		n, err := unix.Read(fd, buf)

		switch {
		case errors.Is(err, unix.EAGAIN):
			return records, nil
		case errors.Is(err, unix.EPIPE), errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			return records, err
		}

		head, rest, ok := bytes.Cut(buf[:n], []byte(";"))
		if !ok {
			continue
		}

		fields := strings.Split(string(head), ",")
		if len(fields) < 2 {
			continue
		}

		seq, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}

		message, _, _ := bytes.Cut(rest, []byte("\n"))
		records = append(records, Record{Seq: seq, Message: string(message)})
	}
}

// setClock sets the wall clock.
func setClock(t time.Time) error {
	ts := unix.NsecToTimespec(t.UnixNano())

	return unix.ClockSettime(unix.CLOCK_REALTIME, &ts)
}

// run runs a command the barrier needs, bounded, and refuses unless it succeeds.
func run(ctx context.Context, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, commandBound)
	defer cancel()

	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}

	return nil
}

// runningServices is the system's running service units, by name.
func runningServices(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, commandBound)
	defer cancel()

	out, err := exec.CommandContext(ctx, "systemctl", "list-units", "--type=service", "--state=running",
		"--no-legend", "--plain", "--no-pager").Output()
	if err != nil {
		return nil, fmt.Errorf("list the running services: %w", err)
	}

	var names []string

	for _, line := range strings.Split(string(out), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			names = append(names, fields[0])
		}
	}

	return names, nil
}
