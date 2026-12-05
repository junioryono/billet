package app

import (
	"os"
	"testing"

	"github.com/junioryono/billet/internal/hosttype"
)

// TestMain pins what this host says it is to a host off EC2, so a test that reaches a
// Firecracker node's contribution reads the same on a probed EC2 runner as anywhere;
// the tests of the type's rule set it themselves.
func TestMain(m *testing.M) {
	readHostType = func() hosttype.Answer { return hosttype.Answer{Kind: hosttype.NotEC2} }
	os.Exit(m.Run())
}
