//go:build !linux

package guestagentstate

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"runtime"
)

// errNotLinux is the service asked to run anywhere but a Linux guest.
var errNotLinux = errors.New("guestagentstate: the agent's state service runs inside a Linux guest, and this is " +
	runtime.GOOS)

// Listen refuses outside a Linux guest.
func Listen() (*os.File, error) { return nil, errNotLinux }

// Serve refuses outside a Linux guest.
func Serve(context.Context, *os.File, func(context.Context) Answer, *slog.Logger) error {
	return errNotLinux
}
