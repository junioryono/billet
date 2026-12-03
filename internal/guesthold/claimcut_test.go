package guesthold

import (
	"bufio"
	"io"
	"net"
	"testing"
)

// A CLAIM CUT SHORT IS COULD-NOT-TELL, NEVER A GUEST THAT CLAIMS NOTHING (#518): a connection
// that ends partway through the claim's line is asked again, where one that ends before any
// byte of it is a guest older than the claim.
func TestAClaimCutShortIsAskedAgain(t *testing.T) {
	t.Parallel()

	node, guest := net.Pipe()

	go func() {
		defer guest.Close()

		if _, err := io.WriteString(guest, Held+"\n"); err != nil {
			return
		}

		if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil {
			return
		}

		// HALF A CLAIM, and the connection ends.
		if _, err := io.WriteString(guest, Claimed+" "+claimCommit[:20]); err != nil {
			return
		}
	}()

	_, _, claimed, err := AskClaim(node)
	if err == nil || claimed {
		t.Errorf("a claim cut short: AskClaim = %t, %v, want an error the caller asks again", claimed, err)
	}
}
