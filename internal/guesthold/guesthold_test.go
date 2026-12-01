package guesthold

import (
	"bufio"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// aFork is a guest at its hold whose barrier passes with id, counting its runs and
// keeping the node's time it was given.
func aFork(id Identity) (*Fork, *atomic.Int32, *atomic.Int64) {
	var runs atomic.Int32

	var host atomic.Int64

	return &Fork{Prove: func(h, _ time.Time) (Identity, string) {
		runs.Add(1)
		host.Store(h.UnixNano())

		return id, ""
	}}, &runs, &host
}

var anIdentity = Identity{MachineID: "0123456789abcdef", HostKeys: "1123456789abcdef", Hostname: "2123456789abcdef",
	Docker: "3123456789abcdef"}

// answer serves one connection as the guest does, on a pipe, and reports whether it
// released the guest.
func answer(t *testing.T, fork *Fork) (net.Conn, <-chan bool) {
	t.Helper()

	node, guest := net.Pipe()
	released := make(chan bool, 1)

	go func() {
		defer guest.Close()

		ok, err := Answer(guest, fork)
		released <- ok && err == nil
	}()

	return node, released
}

// A FORK IS RELEASED ONLY ONCE IT PROVED ITSELF UNIQUE, on a connection of its own: the
// proof leaves it held, and the node's time reaches its barrier.
func TestAForkIsReleasedOnlyOnceItProvedItselfUnique(t *testing.T) {
	t.Parallel()

	fork, runs, host := aFork(anIdentity)
	now := time.Now()

	node, released := answer(t, fork)

	id, err := ProveUnique(node, func() time.Time { return now })
	if err != nil {
		t.Fatalf("ProveUnique: %v", err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if id != anIdentity {
		t.Errorf("proved %+v, want %+v", id, anIdentity)
	}

	if host.Load() != now.UnixNano() {
		t.Errorf("the barrier was given %d, want the node's %d", host.Load(), now.UnixNano())
	}

	if <-released {
		t.Fatal("the proof released the guest")
	}

	node, released = answer(t, fork)

	if err := ReleaseHeld(node); err != nil {
		t.Fatalf("ReleaseHeld: %v", err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if !<-released {
		t.Error("a proved fork was not released")
	}

	if runs.Load() != 1 {
		t.Errorf("the barrier ran %d times, want once", runs.Load())
	}
}

// A PROOF IS GIVEN THE BARRIER'S BOUND, not the line's the connection began with: a
// barrier that outlasts the line's still answers.
func TestAProofIsGivenTheBarriersBound(t *testing.T) {
	t.Parallel()

	fork := &Fork{Prove: func(time.Time, time.Time) (Identity, string) {
		time.Sleep(300 * time.Millisecond)

		return anIdentity, ""
	}}

	node, guest := net.Pipe()

	if err := guest.SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}

	go func() {
		defer guest.Close()

		if _, err := Answer(guest, fork); err != nil {
			t.Errorf("Answer: %v", err)
		}
	}()

	if id, err := ProveUnique(node, time.Now); err != nil || id != anIdentity {
		t.Errorf("a barrier longer than the line's bound: ProveUnique = %+v, %v", id, err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}
}

// A RELEASE BEFORE A PROOF LEAVES THE GUEST HELD: a node that never asks, an older one
// among them, never runs a fork that holds its golden's identity.
func TestAReleaseBeforeAProofLeavesTheGuestHeld(t *testing.T) {
	t.Parallel()

	fork, runs, _ := aFork(anIdentity)
	node, released := answer(t, fork)

	r := bufio.NewReader(node)
	if err := Expect(r, Held); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(node, Release+"\n"); err != nil {
		t.Fatal(err)
	}

	if line, err := ReadLine(r); err == nil {
		t.Errorf("an unproved fork answered a release with %q", line)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if <-released {
		t.Error("an unproved fork was released")
	}

	if runs.Load() != 0 {
		t.Errorf("a release ran the barrier %d times", runs.Load())
	}
}

// A PASS IS KEPT: a node that lost its proof asks again and reads the same one, never a
// second identity; and a refusal is not, so nothing that ended one run, a question
// asked of the golden before its capture among them, outlives it.
func TestAPassIsKeptAndARefusalIsNot(t *testing.T) {
	t.Parallel()

	fork, runs, _ := aFork(anIdentity)

	for range 3 {
		node, _ := answer(t, fork)

		id, err := ProveUnique(node, time.Now)
		if err != nil || id != anIdentity {
			t.Fatalf("ProveUnique = %+v, %v", id, err)
		}

		if err := node.Close(); err != nil {
			t.Fatal(err)
		}
	}

	if runs.Load() != 1 {
		t.Errorf("three proofs ran the barrier %d times, want once", runs.Load())
	}

	var tries atomic.Int32

	refusedOnce := &Fork{Prove: func(time.Time, time.Time) (Identity, string) {
		if tries.Add(1) == 1 {
			return Identity{}, RefusedReseed
		}

		return anIdentity, ""
	}}

	for i, want := range []error{ErrNotUnique, nil} {
		node, _ := answer(t, refusedOnce)

		if _, err := ProveUnique(node, time.Now); !errors.Is(err, want) || (want == nil && err != nil) {
			t.Errorf("ask %d = %v, want %v", i+1, err, want)
		}

		if err := node.Close(); err != nil {
			t.Fatal(err)
		}
	}

	if tries.Load() != 2 {
		t.Errorf("a refusal then a question ran the barrier %d times, want twice", tries.Load())
	}
}

// THE FORK'S CLOCK IS JUDGED AS ITS PROOF ARRIVES: one outside ClockTolerance of the
// node's is a final refusal, whatever the guest checked.
func TestAForksClockIsJudgedAsItsProofArrives(t *testing.T) {
	t.Parallel()

	now := time.Now()

	for skew, want := range map[time.Duration]error{
		0: nil, 900 * time.Millisecond: nil, -900 * time.Millisecond: nil,
		5 * time.Second: ErrNotUnique, -5 * time.Second: ErrNotUnique,
	} {
		proof := "held\nunique " + anIdentity.String() + " clock " +
			strconv.FormatInt(now.Add(skew).UnixNano(), 10) + "\n"

		_, err := ProveUnique(struct {
			io.Reader
			io.Writer
		}{strings.NewReader(proof), io.Discard}, func() time.Time { return now })

		var refusal *RefusalError
		if want == nil && err != nil {
			t.Errorf("a clock %s off = %v, want it accepted", skew, err)
		}

		if want != nil && (!errors.Is(err, want) || !Final(err) || !errors.As(err, &refusal) ||
			refusal.Reason != RefusedClock) {
			t.Errorf("a clock %s off = %v, want a final refusal for the clock", skew, err)
		}
	}
}

// A PROVED FORK IS NOT JUDGED AS A GOLDEN: what starts in it after its proof is its
// own, and its release is not refused for it.
func TestAProvedForkIsNotJudgedUnfit(t *testing.T) {
	t.Parallel()

	fork, _, _ := aFork(anIdentity)

	var unfit atomic.Bool

	fork.Unfit = func() string {
		if unfit.Load() {
			return RefusedServices
		}

		return ""
	}

	node, _ := answer(t, fork)
	if _, err := ProveUnique(node, time.Now); err != nil {
		t.Fatal(err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	unfit.Store(true)

	node, released := answer(t, fork)

	if err := ReleaseHeld(node); err != nil {
		t.Errorf("ReleaseHeld of a proved fork = %v", err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if !<-released {
		t.Error("a proved fork was not released")
	}
}

// A FORK THAT CANNOT BE MADE UNIQUE IS REFUSED FOR GOOD, with its closed reason, and a
// reason outside the set is read as unknown, never quoted.
func TestAForkThatCannotBeMadeUniqueIsRefusedForGood(t *testing.T) {
	t.Parallel()

	for _, reason := range []string{RefusedReseed, RefusedClock, RefusedIdentity, RefusedServices} {
		fork := &Fork{Prove: func(time.Time, time.Time) (Identity, string) { return Identity{}, reason }}
		node, released := answer(t, fork)

		_, err := ProveUnique(node, time.Now)

		var refusal *RefusalError
		if !errors.Is(err, ErrNotUnique) || !Final(err) || !errors.As(err, &refusal) || refusal.Reason != reason {
			t.Errorf("a fork refused for %s = %v, want a final ErrNotUnique naming it", reason, err)
		}

		if err := node.Close(); err != nil {
			t.Fatal(err)
		}

		if <-released {
			t.Errorf("a fork refused for %s was released", reason)
		}
	}

	_, err := ProveUnique(struct {
		io.Reader
		io.Writer
	}{strings.NewReader("held\nnot-unique secret-token-1234\n"), io.Discard}, time.Now)

	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Reason != "unknown" || strings.Contains(err.Error(), "secret") {
		t.Errorf("a reason outside the set = %v, want unknown and unquoted", err)
	}
}

// AN UNFIT GOLDEN IS NEVER CAPTURED: it answers "unfit" rather than "held", which a
// capture and a proof both read as final.
func TestAnUnfitGoldenIsNeverCaptured(t *testing.T) {
	t.Parallel()

	fork, runs, _ := aFork(anIdentity)
	fork.Unfit = func() string { return RefusedServices }

	node, _ := answer(t, fork)

	if err := AwaitHeld(node); !errors.Is(err, ErrUnfit) || !Final(err) {
		t.Errorf("AwaitHeld of an unfit golden = %v, want a final ErrUnfit", err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	node, _ = answer(t, fork)

	if _, err := ProveUnique(node, time.Now); !errors.Is(err, ErrUnfit) {
		t.Errorf("ProveUnique of an unfit guest = %v, want ErrUnfit", err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	node, _ = answer(t, fork)

	if err := ReleaseHeld(node); !errors.Is(err, ErrUnfit) || !Final(err) {
		t.Errorf("ReleaseHeld of an unfit guest = %v, want a final ErrUnfit", err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if runs.Load() != 0 {
		t.Errorf("an unfit guest ran its barrier %d times", runs.Load())
	}
}

// A FORK ALREADY RELEASED CANNOT BE PROVED: no node released one before reading its
// proof, so a fork asked for one and found released is final, never trusted.
func TestAForkAlreadyReleasedCannotBeProved(t *testing.T) {
	t.Parallel()

	for _, said := range []string{Released + "\n", Held + "\n" + Released + "\n"} {
		_, err := ProveUnique(struct {
			io.Reader
			io.Writer
		}{strings.NewReader(said), io.Discard}, time.Now)
		if !errors.Is(err, ErrReleasedUnproved) || !Final(err) {
			t.Errorf("ProveUnique of a fork that said %q = %v, want a final ErrReleasedUnproved", said, err)
		}
	}
}

// AN IDENTITY IS FOUR DIGESTS, and anything else in a proof is not a proof: asked
// again, never final.
func TestAProofThatIsNotOneIsAskedAgain(t *testing.T) {
	t.Parallel()

	clock := " clock " + strconv.FormatInt(time.Now().UnixNano(), 10)

	for _, proof := range []string{
		"unique 0123456789abcdef 1123456789abcdef 2123456789abcdef" + clock,
		"unique 0123456789ABCDEF 1123456789abcdef 2123456789abcdef 3123456789abcdef" + clock,
		"unique 0123456789abcde 1123456789abcdef 2123456789abcdef 3123456789abcdef" + clock,
		"unique  0123456789abcdef 1123456789abcdef 2123456789abcdef 3123456789abcdef" + clock,
		"unique 0123456789abcdef 1123456789abcdef 2123456789abcdef 3123456789abcdef",
		"unique 0123456789abcdef 1123456789abcdef 2123456789abcdef 3123456789abcdef clock soon",
		"unique 0123456789abcdef 1123456789abcdef 2123456789abcdef 3123456789abcdef clock -1",
	} {
		_, err := ProveUnique(struct {
			io.Reader
			io.Writer
		}{strings.NewReader("held\n" + proof + "\n"), io.Discard}, time.Now)
		if err == nil || Final(err) {
			t.Errorf("a proof %q = %v, want one asked again", proof, err)
		}
	}

	if id, err := ParseIdentity(anIdentity.String()); err != nil || id != anIdentity {
		t.Errorf("ParseIdentity(String) = %+v, %v", id, err)
	}
}

// A CAPTURE'S QUESTION LEAVES THE GUEST HELD: it reads "held" and hangs up, and the
// guest is still at its hold for the next connection.
func TestACapturesQuestionLeavesTheGuestHeld(t *testing.T) {
	t.Parallel()

	fork, _, _ := aFork(anIdentity)
	node, released := answer(t, fork)

	if err := AwaitHeld(node); err != nil {
		t.Fatalf("AwaitHeld: %v", err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if <-released {
		t.Error("a capture's question released the guest")
	}
}

// ANY OTHER WORD IS NOT A GUEST AT ITS HOLD, and is never quoted back; a line with no
// end is refused once it is longer than any line of the protocol.
func TestAnythingButTheWordIsRefusedUnquoted(t *testing.T) {
	t.Parallel()

	for _, answer := range []string{"HELD\n", "held \n", "release\n", "secret-token-1234\n"} {
		if err := AwaitHeld(strings.NewReader(answer)); !errors.Is(err, ErrNotHeld) {
			t.Errorf("AwaitHeld(%q) = %v, want ErrNotHeld", answer, err)
		}
	}

	if err := AwaitHeld(strings.NewReader("secret-token-1234\n")); strings.Contains(err.Error(), "secret") {
		t.Errorf("a refusal quoted what the guest wrote: %v", err)
	}

	if _, err := ReadLine(bufio.NewReader(strings.NewReader(strings.Repeat("h", 200)))); err == nil {
		t.Error("ReadLine accepted a line longer than any line of the protocol")
	}

	if err := AwaitHeld(strings.NewReader("hel")); !errors.Is(err, io.EOF) {
		t.Errorf("AwaitHeld of a cut line = %v, want EOF", err)
	}
}

// A PROVED GUEST TOLD ANYTHING BUT "release" STAYS HELD.
func TestAGuestToldAnythingElseStaysHeld(t *testing.T) {
	t.Parallel()

	for _, said := range []string{"releasE\n", "release now\n", "\n", "unique soon\n"} {
		fork, _, _ := aFork(anIdentity)

		node, _ := answer(t, fork)
		if _, err := ProveUnique(node, time.Now); err != nil {
			t.Fatal(err)
		}

		if err := node.Close(); err != nil {
			t.Fatal(err)
		}

		node, released := answer(t, fork)

		r := bufio.NewReader(node)
		if err := Expect(r, Held); err != nil {
			t.Fatal(err)
		}

		if _, err := io.WriteString(node, said); err != nil {
			t.Fatal(err)
		}

		if err := node.Close(); err != nil {
			t.Fatal(err)
		}

		if <-released {
			t.Errorf("a guest told %q was released", said)
		}
	}
}

// A FORK ALREADY RELEASED IS RELEASED: its "released" at once is the answer, and it is
// told nothing more.
func TestAForkAlreadyReleasedIsReleased(t *testing.T) {
	t.Parallel()

	node, guest := net.Pipe()

	told := make(chan string, 1)

	go func() {
		defer guest.Close()

		if err := AnswerReleased(guest); err != nil {
			t.Errorf("AnswerReleased: %v", err)
		}

		rest, err := io.ReadAll(guest)
		if err != nil {
			rest = []byte("unreadable: " + err.Error())
		}

		told <- string(rest)
	}()

	if err := ReleaseHeld(node); err != nil {
		t.Fatalf("ReleaseHeld of a released fork: %v", err)
	}

	if err := node.Close(); err != nil {
		t.Fatal(err)
	}

	if rest := <-told; rest != "" {
		t.Errorf("a released fork was told %q", rest)
	}

	if err := ReleaseHeld(struct {
		io.Reader
		io.Writer
	}{strings.NewReader("busy\n"), io.Discard}); !errors.Is(err, ErrNotHeld) {
		t.Errorf("ReleaseHeld of a stranger = %v, want ErrNotHeld", err)
	}
}
