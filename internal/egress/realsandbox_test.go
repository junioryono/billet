package egress

import "testing"

// RealSandbox and InRealSandbox are internal/realsandbox's Enter and Inside, answering the
// sandbox's tag, set by realsandboxhook_linux_test.go: this package's own tests cannot import
// realsandbox, which imports this package, so an external test file sets them (#1299).
var (
	RealSandbox   func(t *testing.T) (string, bool)
	InRealSandbox func(t *testing.T) string
)
