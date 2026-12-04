//go:build !linux

package realsandbox

import "testing"

// Enter skips: a real Firecracker test runs on Linux alone.
func Enter(t *testing.T) (Sandbox, bool) {
	t.Helper()
	t.Skip("realsandbox: a real Firecracker test runs on Linux alone")

	return outerRun, false
}

// Inside skips, as Enter does.
func Inside(t *testing.T) Sandbox {
	t.Helper()
	t.Skip("realsandbox: a sandbox is a Linux network namespace")

	return outerRun
}

// Build skips, as Enter does.
func Build(t *testing.T) Sandbox {
	t.Helper()
	t.Skip("realsandbox: a sandbox is a Linux network namespace")

	return Sandbox{}
}
