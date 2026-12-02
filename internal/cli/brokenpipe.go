package cli

import (
	"os"
	"os/signal"
	"syscall"
)

// ReportBrokenPipes makes a write to a standard stream whose reader has gone
// return an error (EPIPE) for the rest of the process's life, rather than end the
// process with SIGPIPE before the write returns (#1108). A command that prints a
// secret once calls it before it commits the secret, so a closed stdout or stderr
// reaches the command's own recovery: the secret's id named for its revocation, or
// the secret still written to the stream that stands.
//
// It is a command's choice rather than every command's: a command whose output is
// cut short by `| head` ends quietly, as a Unix filter does. The signal is
// notified, not ignored, because an ignored SIGPIPE is inherited across exec by
// every process billet starts.
func ReportBrokenPipes() {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
}
