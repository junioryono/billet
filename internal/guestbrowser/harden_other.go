//go:build !linux

package guestbrowser

import "errors"

// Harden refuses: the engine runs in a Linux guest alone.
func Harden(string) error {
	return errors.New("guestbrowser: the browser engine runs only in a Linux guest")
}
