//go:build !linux

package guestcheckout

import "context"

// AppsFreezer freezes a guest's applications, on Linux alone.
type AppsFreezer struct {
	Root string
}

// Freeze refuses: only a Linux guest is suspended.
func (*AppsFreezer) Freeze(context.Context) error { return errNotLinux }

// Thaw refuses: only a Linux guest is suspended.
func (*AppsFreezer) Thaw(context.Context) error { return errNotLinux }
