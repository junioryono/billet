//go:build !linux

package guesthold

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"runtime"
)

// Serve refuses: the hold runs inside a Linux guest, and this is not Linux.
func Serve(context.Context, *Fork, *slog.Logger) (*os.File, error) {
	return nil, fmt.Errorf("billet guest hold runs inside a Linux guest, and this is %s", runtime.GOOS)
}

// ServeReleased refuses, as Serve does.
func ServeReleased(context.Context, *os.File, *slog.Logger) error {
	return fmt.Errorf("billet guest hold runs inside a Linux guest, and this is %s", runtime.GOOS)
}
