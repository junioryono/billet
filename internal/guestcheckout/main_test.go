package guestcheckout

import (
	"os"
	"testing"
)

// TestMain keeps every fixture's report to its repository's own configuration: the
// account running the tests may configure git for itself (a URL rewrite is common), which
// would read every fixture as unread. A test of the owner's configuration names its files.
func TestMain(m *testing.M) {
	ownerConfigFiles = func(uint32) ([]string, error) { return nil, nil }

	os.Exit(m.Run())
}
