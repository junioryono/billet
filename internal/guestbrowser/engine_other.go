//go:build !linux

package guestbrowser

import (
	"context"
	"fmt"
	"runtime"
)

// Serve refuses: the engine runs inside a Linux guest, and this is not Linux.
func Serve(context.Context, Config) error {
	return fmt.Errorf("billet guest browser runs inside a Linux guest, and this is %s", runtime.GOOS)
}
