//go:build !linux

package agentguest

import (
	"errors"

	"github.com/junioryono/billet/internal/agentauth"
)

// ErrMounted is a target that already holds a CephFS mount.
var ErrMounted = errors.New("agentguest: a home is already mounted there")

var errNotLinux = errors.New("agentguest: a credential home is mounted only in a Linux guest")

// Mount refuses: a home is mounted by a Linux guest's kernel client.
func Mount(agentauth.Home, string, int, int) error { return errNotLinux }

// Unmount refuses for the same reason.
func Unmount(string) error { return errNotLinux }

// makeAgentDirs refuses for the same reason.
func makeAgentDirs(string, HomeOwner, bool) error { return errNotLinux }
