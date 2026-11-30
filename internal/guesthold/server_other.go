//go:build !linux

package guesthold

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
)

// Serve refuses: the hold runs inside a Linux guest, and this is not Linux.
func Serve(context.Context, *slog.Logger) error {
	return fmt.Errorf("billet guest hold runs inside a Linux guest, and this is %s", runtime.GOOS)
}
