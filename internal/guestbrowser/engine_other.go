//go:build !linux

package guestbrowser

import (
	"context"
	"fmt"
	"os"
	"runtime"
)

// Serve refuses: the engine runs inside a Linux guest, and this is not Linux.
func Serve(context.Context, Config) error {
	return fmt.Errorf("billet guest browser runs inside a Linux guest, and this is %s", runtime.GOOS)
}

// extendedAccess reads no access list off Linux, where the engine never serves: the
// policy check's mode bits alone are what its tests there exercise.
func extendedAccess(*os.File) (bool, error) { return false, nil }
