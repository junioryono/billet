package integration_test

import (
	"net"
	"os"
	"testing"

	"github.com/junioryono/billet/internal/relayterm"
)

// THE OWNER'S TERMINAL ON GUEST A, for signing in to the shared home (#1155): run as the
// owner, in a terminal of their own (a tmux session the run names), it connects to the
// socket TestRealAgentHomeFromTwoGuests lends guest A's terminal on and is the same terminal
// end `billet jobs attach` is. The owner signs in themselves; nothing here sees what they
// type, and the test that lends the terminal reads none of it.
//
// It skips unless BILLET_AGENTHOME_LOGIN_CLIENT names that socket, and it must be run as
// the binary itself (integration.test -test.run '^TestAgentHomeLoginClient$'), never under
// `go test`, whose output is not a terminal.
func TestAgentHomeLoginClient(t *testing.T) {
	socket := os.Getenv("BILLET_AGENTHOME_LOGIN_CLIENT")
	if socket == "" {
		t.Skip("BILLET_AGENTHOME_LOGIN_CLIENT is unset; this is the owner's terminal for TestRealAgentHomeFromTwoGuests")
	}

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
	if err != nil {
		t.Fatalf("reach guest A's terminal: %v", err)
	}

	status, err := relayterm.Run(t.Context(), os.Stdin, os.Stdout, conn)
	if err != nil {
		t.Fatalf("the session ended without its shell's status: %v", err)
	}

	t.Logf("the shell in guest A ended with status %d", status)
}
