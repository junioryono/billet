package guesthold

import (
	"bufio"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

const (
	claimCommit = "0123456789abcdef0123456789abcdef01234567"
	claimDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// A GOLDEN BUILD'S GUEST CLAIMS THE APPLICATION IT BUILT (#518), asked at its hold, and a
// node reads the claim whole: what it built, or that it built none.
func TestABuildsGuestClaimsWhatItBuilt(t *testing.T) {
	t.Parallel()

	fork, _, _ := aFork(anIdentity)
	fork.Claim = func() (string, string) { return claimCommit, claimDigest }

	node, released := answer(t, fork)

	commit, digest, claimed, err := AskClaim(node)
	if err != nil || !claimed || commit != claimCommit || digest != claimDigest {
		t.Errorf("AskClaim = %q, %q, %t, %v, want the build's claim", commit, digest, claimed, err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if <-released {
		t.Error("a claim released the guest")
	}

	// A GUEST WITH NOTHING TO CLAIM, or a claim that is not whole, claims none.
	for name, claim := range map[string]func() (string, string){
		"nothing":             nil,
		"empty":               func() (string, string) { return "", "" },
		"a short commit":      func() (string, string) { return "0123", claimDigest },
		"a digest of no kind": func() (string, string) { return claimCommit, "md5:0123" },
		"a digest cut short":  func() (string, string) { return claimCommit, "sha256:0123" },
	} {
		fork, _, _ := aFork(anIdentity)
		fork.Claim = claim

		node, _ := answer(t, fork)

		if _, _, claimed, err := AskClaim(node); err != nil || claimed {
			t.Errorf("%s: AskClaim = %t, %v, want unclaimed", name, claimed, err)
		}

		if err := node.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A FORK CLAIMS NOTHING: what it runs is its golden's, judged at the golden's capture, and a
// fork that proved itself unique is never asked to build anything.
func TestAProvedForkClaimsNothing(t *testing.T) {
	t.Parallel()

	fork, _, _ := aFork(anIdentity)
	fork.Claim = func() (string, string) { return claimCommit, claimDigest }

	node, _ := answer(t, fork)

	if _, err := ProveUnique(node, time.Now); err != nil {
		t.Fatalf("ProveUnique: %v", err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	node, _ = answer(t, fork)

	if _, _, claimed, err := AskClaim(node); err != nil || claimed {
		t.Errorf("a proved fork: AskClaim = %t, %v, want unclaimed", claimed, err)
	}
}

// A GUEST WHOSE BILLET PREDATES THE CLAIM answers nothing and ends the connection before a
// byte of a claim: ErrClaimUnanswered, which the caller asks again before it reads the guest
// as having built none, since a connection cut there looks the same.
func TestAGuestOlderThanTheClaimClaimsNothing(t *testing.T) {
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
	}()

	if _, _, claimed, err := AskClaim(node); !errors.Is(err, ErrClaimUnanswered) || claimed {
		t.Errorf("an older guest: AskClaim = %t, %v, want ErrClaimUnanswered", claimed, err)
	}
}

// A CLAIM THAT IS NOT ONE, OR A GUEST THAT REFUSES, IS NEVER READ AS A CLAIM: the claim's
// words held whole, and a build that failed refused for good, its reason the closed set's.
func TestAClaimIsReadWholeOrRefused(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]string{
		"another word":          "built " + claimCommit + " " + claimDigest,
		"a commit that is none": Claimed + " main " + claimDigest,
		"no digest":             Claimed + " " + claimCommit,
		"another last word":     Claimed + " " + claimCommit + " " + claimDigest + " runs",
	} {
		node, guest := net.Pipe()

		go func() {
			defer guest.Close()

			if _, err := io.WriteString(guest, Held+"\n"); err != nil {
				return
			}

			if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil {
				return
			}

			if _, err := io.WriteString(guest, answer+"\n"); err != nil {
				return
			}
		}()

		if _, _, claimed, err := AskClaim(node); !errors.Is(err, ErrNotHeld) || claimed ||
			strings.Contains(err.Error(), claimCommit) {
			t.Errorf("%s: AskClaim = %t, %v, want ErrNotHeld quoting nothing", name, claimed, err)
		}
	}

	fork, _, _ := aFork(anIdentity)
	fork.Unfit = func() string { return RefusedBuild }

	node, _ := answer(t, fork)

	_, _, claimed, err := AskClaim(node)

	var refusal *RefusalError
	if !errors.Is(err, ErrUnfit) || !Final(err) || claimed || !errors.As(err, &refusal) || refusal.Reason != RefusedBuild {
		t.Errorf("a failed build: AskClaim = %t, %v, want a final ErrUnfit for its build", claimed, err)
	}
}

// A GUEST THAT CLAIMS ITS BUILD WITHOUT "STARTS" CLAIMS NONE (#518): it is older than a
// workspace's start, so every workspace restored from it would run its warm services alone.
func TestAClaimWithoutStartsIsNone(t *testing.T) {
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

		_, _ = io.WriteString(guest, Claimed+" "+claimCommit+" "+claimDigest+"\n") //nolint:errcheck // the node's read decides
	}()

	if commit, digest, claimed, err := AskClaim(node); err != nil || claimed || commit != "" || digest != "" {
		t.Errorf("a claim without starts: AskClaim = %q %q %t, %v, want no claim", commit, digest, claimed, err)
	}
}
