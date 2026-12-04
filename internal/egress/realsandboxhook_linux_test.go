//go:build linux

package egress_test

import (
	"testing"

	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/realsandbox"
)

func init() {
	egress.RealSandbox = enterRealSandbox
	egress.InRealSandbox = inRealSandbox
}

// enterRealSandbox is realsandbox.Enter, answering the sandbox's tag.
func enterRealSandbox(t *testing.T) (string, bool) {
	t.Helper()

	s, ok := realsandbox.Enter(t)
	if !ok {
		return "", false
	}

	return s.Tag(), true
}

// inRealSandbox is realsandbox.Inside's tag.
func inRealSandbox(t *testing.T) string {
	t.Helper()

	return realsandbox.Inside(t).Tag()
}
