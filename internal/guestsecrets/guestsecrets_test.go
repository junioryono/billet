package guestsecrets

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/workspacesecret"
)

// sample is a set of one environment variable and one file.
func sample() Set {
	return Set{Epoch: 3, Sequence: 7, Entries: []workspacesecret.Delivered{
		{Target: workspacesecret.TargetEnv, Name: "API_KEY", Value: workspacesecret.NewValue([]byte("s3cr3t-v4lue"))},
		{Target: workspacesecret.TargetFile, Name: "api/.env", Value: workspacesecret.NewValue([]byte("A=1\nB=2\n"))},
	}}
}

// pushThrough runs Push against Receive over a pipe, apply answering for the receiver.
func pushThrough(t *testing.T, set Set, apply func(Set) Answer) (Answer, error) {
	t.Helper()

	node, guest := pipe(t)

	done := make(chan error, 1)

	go func() {
		defer guest.Close()

		done <- Receive(guest, Handlers{Set: apply})
	}()

	answer, err := Push(t.Context(), node, set)
	_ = node.Close()

	if rerr := <-done; rerr != nil {
		t.Logf("the receiver's exchange ended: %v", rerr)
	}

	return answer, err
}

// A SET PUSHED IS THE SET RECEIVED, whole, and the receiver's answer is the node's.
func TestAPushedSetIsReceivedWholeAndAnswered(t *testing.T) {
	t.Parallel()

	var got Set

	answer, err := pushThrough(t, sample(), func(s Set) Answer {
		got = s

		return Answer{Outcome: Applied, Unplaced: 1}
	})
	if err != nil {
		t.Fatalf("the push failed: %v", err)
	}

	if answer.Outcome != Applied || answer.Unplaced != 1 {
		t.Errorf("answered %+v, want applied with one unplaced", answer)
	}

	want := sample()
	if !got.Same(want) || len(got.Entries) != len(want.Entries) {
		t.Fatalf("received %v, want %v", got, want)
	}

	for i, e := range got.Entries {
		w := want.Entries[i]
		if e.Target != w.Target || e.Name != w.Name || !bytes.Equal(e.Value.Reveal(), w.Value.Reveal()) {
			t.Errorf("entry %d received as %s %s, not as it was sent", i, e.Target, e.Name)
		}
	}
}

// EVERY ANSWER IS READ BACK AS IT WAS WRITTEN, the superseded one with the identity the
// guest holds.
func TestEveryAnswerIsReadAsItWasWritten(t *testing.T) {
	t.Parallel()

	for _, want := range []Answer{
		{Outcome: Applied},
		{Outcome: Applied, Unplaced: 12},
		{Outcome: Superseded, Held: Set{Epoch: 9, Sequence: 2}},
		{Outcome: Refused, Reason: ReasonMalformed},
		{Outcome: Refused, Reason: ReasonRules},
		{Outcome: Refused, Reason: ReasonStore},
	} {
		got, err := pushThrough(t, sample(), func(Set) Answer { return want })
		if err != nil {
			t.Errorf("%+v: %v", want, err)

			continue
		}

		if got.Outcome != want.Outcome || got.Reason != want.Reason || got.Unplaced != want.Unplaced ||
			!got.Held.Same(want.Held) {
			t.Errorf("answered %+v, read %+v", want, got)
		}
	}
}

// ANYTHING BUT ONE OF THE THREE ANSWERS IS COULD-NOT-TELL, never one of them.
func TestAnAnswerThatIsNoneOfTheThreeIsUnanswered(t *testing.T) {
	t.Parallel()

	for _, line := range []string{
		"", "applied", "applied -1", "applied 01", "applied x", "applied 1025", "superseded", "superseded 1",
		"superseded 0 1", "superseded 1 0", "superseded 01 1", "superseded 1 2 3", "refused", "refused why",
		"refused rules extra", "Applied 0", "held", "applied 0 ",
	} {
		if a, err := parseAnswer(line); !errors.Is(err, ErrUnanswered) {
			t.Errorf("%q read as %+v, %v; want ErrUnanswered", line, a, err)
		}
	}
}

// A RECEIVER THAT NEVER ANSWERS, or answers past its bound, is ErrUnanswered.
func TestAReceiverThatClosesWithoutAnAnswerIsUnanswered(t *testing.T) {
	t.Parallel()

	for name, reply := range map[string]string{
		"nothing":         "",
		"a line cut":      "appli",
		"a line too long": strings.Repeat("a", maxLine+10) + "\n",
	} {
		node, guest := pipe(t)

		// WHAT THE NODE WROTE IS READ AND DROPPED, and the reply written and the stream
		// closed; an error on either is the stream the test closes.
		go func() {
			defer guest.Close()

			if _, err := io.Copy(io.Discard, io.LimitReader(guest, int64(maxFrame))); err != nil {
				return
			}
		}()

		go func() {
			defer guest.Close()

			if _, err := io.WriteString(guest, reply); err != nil {
				return
			}
		}()

		_, err := Push(t.Context(), node, sample())
		_ = node.Close()

		if !errors.Is(err, ErrUnanswered) {
			t.Errorf("%s: %v, want ErrUnanswered", name, err)
		}
	}
}

// A FRAME THE RECEIVER CANNOT READ AS ONE SET IS REFUSED MALFORMED, and apply is never
// asked.
func TestAFrameThatIsNotOneSetIsRefusedUnapplied(t *testing.T) {
	t.Parallel()

	body := `{"epoch":1,"sequence":1,"entries":[]}`

	for name, frame := range map[string]string{
		"no header":         body,
		"another word":      "put " + strconv.Itoa(len(body)) + "\n" + body,
		"a length too long": "set " + strconv.Itoa(len(body)+5) + "\n" + body,
		"a padded length":   "set 0" + strconv.Itoa(len(body)) + "\n" + body,
		"a zero length":     "set 0\n",
		"past the bound":    "set " + strconv.Itoa(maxFrame+1) + "\n",
		"an unknown field":  framed(`{"epoch":1,"sequence":1,"entries":[],"more":1}`),
		"two values":        framed(body + `{}`),
		"not json":          framed(`epoch=1`),
		"no entries named":  framed(`{"epoch":1,"sequence":1}`),
		"null entries":      framed(`{"epoch":1,"sequence":1,"entries":null}`),
		"an entry no value": framed(`{"epoch":1,"sequence":1,"entries":[{"target":"env","name":"A"}]}`),
		"a stray delimiter": framed(body + `]`),
	} {
		answer := receiveRaw(t, frame, func(Set) Answer {
			t.Errorf("%s: apply was asked", name)

			return Answer{Outcome: Applied}
		})

		if answer != "refused malformed" {
			t.Errorf("%s: answered %q, want refused malformed", name, answer)
		}
	}
}

// A SET THE RULES REFUSE IS REFUSED BY THE RECEIVER ITSELF, whatever the node checked.
func TestASetTheRulesRefuseIsRefusedByTheReceiver(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"no identity":       `{"epoch":0,"sequence":1,"entries":[]}`,
		"a reserved name":   `{"epoch":1,"sequence":1,"entries":[{"target":"env","name":"PATH","value":"eA=="}]}`,
		"a path in .git":    `{"epoch":1,"sequence":1,"entries":[{"target":"file","name":".git/config","value":""}]}`,
		"a climbing path":   `{"epoch":1,"sequence":1,"entries":[{"target":"file","name":"../x","value":""}]}`,
		"an unknown target": `{"epoch":1,"sequence":1,"entries":[{"target":"argv","name":"X","value":""}]}`,
		"a NUL in env":      `{"epoch":1,"sequence":1,"entries":[{"target":"env","name":"X","value":"AA=="}]}`,
		"a name twice": `{"epoch":1,"sequence":1,"entries":[{"target":"env","name":"X","value":""},` +
			`{"target":"env","name":"X","value":""}]}`,
	} {
		answer := receiveRaw(t, framed(body), func(Set) Answer {
			t.Errorf("%s: apply was asked", name)

			return Answer{Outcome: Applied}
		})

		if answer != "refused rules" {
			t.Errorf("%s: answered %q, want refused rules", name, answer)
		}
	}
}

// framed is body as one frame.
func framed(body string) string { return "set " + strconv.Itoa(len(body)) + "\n" + body }

// receiveRaw hands Receive frame and answers the line it wrote.
func receiveRaw(t *testing.T, frame string, apply func(Set) Answer) string {
	t.Helper()

	node, guest := pipe(t)

	// THE RECEIVER'S OWN BOUND ENDS A FRAME CUT SHORT, as its deadline does in a guest,
	// well before the node stops waiting for its answer.
	if err := guest.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	received := make(chan error, 1)

	go func() {
		defer guest.Close()

		received <- Receive(guest, Handlers{Set: apply})
	}()

	go func() {
		if _, err := io.WriteString(node, frame); err != nil {
			return
		}
	}()

	line, err := bufio.NewReader(node).ReadString('\n')

	// THE RECEIVER'S OWN ERROR IS ITS REFUSAL'S, which the answer says.
	<-received

	if err != nil {
		t.Fatalf("no answer: %v", err)
	}

	return strings.TrimSuffix(line, "\n")
}

// A SET THE RULES REFUSE IS NEVER SENT: Push refuses it before it writes a byte.
func TestPushRefusesASetTheRulesRefuseBeforeItWrites(t *testing.T) {
	t.Parallel()

	var written bytes.Buffer

	bad := sample()
	bad.Entries = append(bad.Entries, workspacesecret.Delivered{Target: workspacesecret.TargetEnv, Name: "LD_PRELOAD",
		Value: workspacesecret.NewValue([]byte("x"))})

	if _, err := Push(t.Context(), &readWriter{w: &written}, bad); err == nil {
		t.Fatal("a set naming LD_PRELOAD was pushed")
	}

	if written.Len() != 0 {
		t.Errorf("%d bytes were written of a set the rules refuse", written.Len())
	}
}

type readWriter struct {
	io.Reader
	w io.Writer
}

func (rw *readWriter) Write(p []byte) (int, error) { return rw.w.Write(p) }

// THE LARGEST SET THE RULES ALLOW IS ONE FRAME the receiver reads: every value at the
// union's bound, and every other name a path at its longest.
func TestTheLargestSetIsOneFrame(t *testing.T) {
	t.Parallel()

	set := largest()
	if err := set.Check(); err != nil {
		t.Fatalf("the largest set is refused by the rules: %v", err)
	}

	frame, err := encode(set)
	if err != nil {
		t.Fatalf("the largest set is not one frame: %v", err)
	}

	got, err := decode(bufio.NewReader(bytes.NewReader(frame)))
	if err != nil || len(got.Entries) != len(set.Entries) {
		t.Fatalf("the largest set read back as %d entries, %v", len(got.Entries), err)
	}
}

// largest is a set at every bound at once: every value of the union's bound, and every
// other name a path at its longest, of the characters JSON writes longest (`&`, which
// encoding/json escapes for HTML as six bytes unless told not to, and U+2028, three
// bytes written as six whatever it is told).
func largest() Set {
	set := Set{Epoch: 1, Sequence: 1}

	per := workspacesecret.MaxFileValue
	for i := range workspacesecret.MaxUnion / per {
		set.Entries = append(set.Entries, workspacesecret.Delivered{Target: workspacesecret.TargetFile,
			Name: fmt.Sprintf("big/%d", i), Value: workspacesecret.NewValue(bytes.Repeat([]byte{0xff}, per))})
	}

	for i := len(set.Entries); i < workspacesecret.MaxEntries; i++ {
		// FOUR COMPONENTS OF AT MOST 255 BYTES, the longest a path holds.
		part := strings.Repeat("&", 250)
		if i%2 == 1 {
			part = strings.Repeat("\u2028", 83)
		}

		name := fmt.Sprintf("d/%04d/", i) + strings.Join([]string{part, part, part, part}, "/")

		set.Entries = append(set.Entries, workspacesecret.Delivered{Target: workspacesecret.TargetFile, Name: name,
			Value: workspacesecret.NewValue(nil)})
	}

	return set
}

// A SET RENDERS BY ITS IDENTITY AND SIZE, never a value, through every logger.
func TestASetNeverRendersAValue(t *testing.T) {
	t.Parallel()

	var logged bytes.Buffer

	log := slog.New(slog.NewJSONHandler(&logged, nil))
	log.Info("set", "set", sample())
	log.Info("answer", "answer", Answer{Outcome: Applied})

	text := logged.String() + fmt.Sprintf("%v %+v %#v", sample(), sample(), sample())

	for _, secret := range []string{"s3cr3t-v4lue", "A=1"} {
		if strings.Contains(text, secret) {
			t.Errorf("a value was rendered:\n%s", text)
		}
	}
}

// A CANCELLED PUSH ENDS, its stream bounded by the caller's deadline.
func TestACancelledPushEnds(t *testing.T) {
	t.Parallel()

	node, guest := pipe(t)
	defer guest.Close()

	go func() {
		if _, err := io.Copy(io.Discard, guest); err != nil {
			return
		}
	}()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	deadlined, stop := context.WithTimeout(context.WithoutCancel(ctx), 1)
	defer stop()

	if _, err := Push(deadlined, node, sample()); err == nil {
		t.Error("a push past its deadline was answered")
	}
}

// pipe is two ends of a stream, each bounded, so a test whose exchange goes wrong fails
// rather than waits for ever.
func pipe(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()

	node, guest := net.Pipe()
	bound := time.Now().Add(10 * time.Second)

	if err := errors.Join(node.SetDeadline(bound), guest.SetDeadline(bound)); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := errors.Join(node.Close(), guest.Close()); err != nil {
			t.Logf("close the pipe: %v", err)
		}
	})

	return node, guest
}
