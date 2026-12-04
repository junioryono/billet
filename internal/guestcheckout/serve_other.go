//go:build !linux

package guestcheckout

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"runtime"
	"time"
)

// errNotLinux is the service asked to run anywhere but a Linux guest.
var errNotLinux = errors.New("guestcheckout: the checkout service runs inside a Linux guest, and this is " +
	runtime.GOOS)

// Mount is a guest's checkout, served only in a Linux guest.
type Mount struct {
	Git
	Device string
	Log    *slog.Logger
	Failed func(error)
	Record string
	Bound  time.Duration
}

var _ Checkout = (*Mount)(nil)

// Freeze refuses outside a Linux guest.
func (m *Mount) Freeze() (func(), error) { return nil, errNotLinux }

// Thaw refuses outside a Linux guest.
func (m *Mount) Thaw(context.Context) error { return errNotLinux }

// Listen refuses outside a Linux guest.
func Listen() (*os.File, error) { return nil, errNotLinux }

// Serve refuses outside a Linux guest.
func Serve(context.Context, *os.File, *Server, *slog.Logger) error { return errNotLinux }

// SystemdAgent is a workspace's coding agent, settled only in a Linux guest.
type SystemdAgent struct {
	Systemctl, Unit string
	Home, Checkout  string
	CgroupRoot      string
	Marker          string
	AttemptEnded    func(ctx context.Context) (bool, error)
	Restart         func(ctx context.Context) error
	Ending          func() error
}

var _ Agent = SystemdAgent{}

// End refuses outside a Linux guest.
func (SystemdAgent) End(context.Context) error { return errNotLinux }

// Sync refuses outside a Linux guest.
func (SystemdAgent) Sync(context.Context) error { return errNotLinux }

// Start refuses outside a Linux guest.
func (SystemdAgent) Start(context.Context) error { return errNotLinux }
