//go:build !linux

package guestsecrets

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"runtime"
)

// DefaultRoot is where a guest holds its workspace's secrets: a ramfs of its own.
const DefaultRoot = "/run/billet/secrets"

// errNotLinux is the receiver asked to run anywhere but a Linux guest.
var errNotLinux = errors.New("guestsecrets: the receiver runs inside a Linux guest, and this is " + runtime.GOOS)

// Store is a guest's secrets, held only in a Linux guest.
type Store struct {
	Root     string
	UID, GID int
	Home     string
	Ramfs    bool
	Log      *slog.Logger
}

// Apply refuses: no set is held outside a Linux guest.
func (s *Store) Apply(Set) Answer { return Answer{Outcome: Refused, Reason: ReasonStore} }

// HoldToken refuses: no token is held outside a Linux guest.
func (s *Store) HoldToken([]byte) TokenAnswer {
	return TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonStore}
}

// Place refuses outside a Linux guest.
func (s *Store) Place(string) (int, error) { return 0, errNotLinux }

// Drop refuses outside a Linux guest.
func (s *Store) Drop() error { return errNotLinux }

// PortFree cannot tell outside a Linux guest.
func PortFree() (bool, error) { return false, errNotLinux }

// Dropped cannot tell outside a Linux guest.
func Dropped(string) (bool, error) { return false, errNotLinux }

// Listen refuses outside a Linux guest.
func Listen() (*os.File, error) { return nil, errNotLinux }

// Serve refuses outside a Linux guest.
func Serve(context.Context, *os.File, Handlers, *slog.Logger) error { return errNotLinux }

// Notify does nothing outside a Linux guest.
func Notify() error { return nil }

// ReadEnvironment holds nothing outside a Linux guest.
func ReadEnvironment(string) ([]string, error) { return nil, nil }
