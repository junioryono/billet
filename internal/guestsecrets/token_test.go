package guestsecrets

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const tokenDocument = `{"repository":"acme/widgets","token":"ghs_TOKEN-NEVER-QUOTED","expiration":"2026-12-03T10:00:00Z"}`

// tokenThrough runs PushToken against Receive over a pipe, h answering for the receiver.
func tokenThrough(t *testing.T, doc []byte, h Handlers) (TokenAnswer, error) {
	t.Helper()

	node, guest := pipe(t)

	done := make(chan error, 1)

	go func() {
		defer guest.Close()

		done <- Receive(guest, h)
	}()

	answer, err := PushToken(t.Context(), node, doc)
	_ = node.Close()

	if rerr := <-done; rerr != nil {
		t.Logf("the receiver's exchange ended: %v", rerr)
	}

	return answer, err
}

// A TOKEN PUSHED IS THE TOKEN RECEIVED, whole, by the token's handler and no other, and the
// document the receiver read is cleared once its handler has it.
func TestAPushedTokenIsReceivedWholeAndCleared(t *testing.T) {
	t.Parallel()

	var (
		got  []byte
		kept []byte
	)

	answer, err := tokenThrough(t, []byte(tokenDocument), Handlers{
		Set: func(Set) Answer {
			t.Error("a token reached the set's handler")

			return Answer{Outcome: Applied}
		},
		Home: func([]byte) HomeAnswer {
			t.Error("a token reached the home's handler")

			return HomeAnswer{Outcome: Mounted}
		},
		Token: func(doc []byte) TokenAnswer {
			got = bytes.Clone(doc)
			kept = doc

			return TokenAnswer{Outcome: Held}
		},
	})
	if err != nil {
		t.Fatalf("the push failed: %v", err)
	}

	if answer.Outcome != Held {
		t.Errorf("answered %+v, want held", answer)
	}

	if string(got) != tokenDocument {
		t.Errorf("received %d bytes, not the document sent", len(got))
	}

	if kept == nil || bytes.ContainsFunc(kept, func(r rune) bool { return r != 0 }) {
		t.Error("the document the receiver read was not cleared once its handler had it")
	}
}

// EVERY ANSWER IS READ BACK AS IT WAS WRITTEN, and one outside the closed set is written
// as the store's own failure, never as what the handler said.
func TestEveryTokenAnswerIsReadAsItWasWritten(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ said, want TokenAnswer }{
		{TokenAnswer{Outcome: Held}, TokenAnswer{Outcome: Held}},
		{TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonRules}, TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonRules}},
		{TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonStore}, TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonStore}},
		{TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonMalformed}, TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonMalformed}},
		{TokenAnswer{Outcome: TokenRefused, Reason: "the guest's own words"}, TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonStore}},
		{TokenAnswer{}, TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonStore}},
	} {
		got, err := tokenThrough(t, []byte(tokenDocument), Handlers{Token: func([]byte) TokenAnswer { return tc.said }})
		if err != nil {
			t.Errorf("%+v: %v", tc.said, err)

			continue
		}

		if got != tc.want {
			t.Errorf("the handler said %+v, read %+v; want %+v", tc.said, got, tc.want)
		}
	}
}

// A GUEST WHOSE RECEIVER HOLDS NO TOKEN SAYS SO, unsupported, and nothing else.
func TestAReceiverWithoutATokenHandlerRefusesItUnsupported(t *testing.T) {
	t.Parallel()

	got, err := tokenThrough(t, []byte(tokenDocument), Handlers{Set: func(Set) Answer {
		t.Error("a token reached the set's handler")

		return Answer{Outcome: Applied}
	}})
	if err != nil || got != (TokenAnswer{Outcome: TokenRefused, Reason: TokenReasonUnsupported}) {
		t.Errorf("answered %+v, %v; want refused unsupported", got, err)
	}
}

// A TOKEN'S FRAME THE RECEIVER CANNOT READ is refused malformed, its handler never asked.
func TestATokenFrameThatDoesNotReadIsRefusedMalformed(t *testing.T) {
	t.Parallel()

	for name, frame := range map[string]string{
		// WHOLE, ONE BYTE PAST: only the bound refuses it.
		"a length past the bound": "token " + strconv.Itoa(MaxTokenDocument+1) + "\n" + strings.Repeat("x", MaxTokenDocument+1),
		"a length of nothing":     "token 0\n",
		"a length padded":         "token 0012\n" + tokenDocument[:12],
		"a body cut short":        "token 4000\n" + tokenDocument,
	} {
		node, guest := pipe(t)
		asked := false

		go func() {
			defer node.Close()

			if _, err := io.WriteString(node, frame); err != nil {
				return
			}
		}()

		var answer bytes.Buffer

		rw := struct {
			io.Reader
			io.Writer
		}{guest, &answer}

		// A FRAME THAT DOES NOT READ IS ITS EXCHANGE'S ERROR, answered all the same.
		if err := Receive(rw, Handlers{Token: func([]byte) TokenAnswer {
			asked = true

			return TokenAnswer{Outcome: Held}
		}}); err == nil {
			t.Errorf("%s: the exchange of a frame that does not read ended without an error", name)
		}

		if asked || answer.String() != "refused malformed\n" {
			t.Errorf("%s: answered %q, handler asked %v; want refused malformed, unasked", name, answer.String(), asked)
		}
	}
}

// ANYTHING BUT HELD OR A REFUSAL OF THE CLOSED SET IS COULD-NOT-TELL.
func TestATokenAnswerThatIsNeitherIsUnanswered(t *testing.T) {
	t.Parallel()

	for _, line := range []string{
		"", "Held", "held ", "held now", "refused", "refused why", "refused rules extra", "applied 0", "mounted",
	} {
		if a, err := parseTokenAnswer(line); !errors.Is(err, ErrUnanswered) {
			t.Errorf("%q read as %+v, %v; want ErrUnanswered", line, a, err)
		}
	}
}

// A DOCUMENT NO RECEIVER WOULD READ IS NEVER WRITTEN: refused before anything is sent.
func TestPushTokenRefusesADocumentPastItsBoundBeforeItWrites(t *testing.T) {
	t.Parallel()

	for name, doc := range map[string][]byte{
		"empty":          nil,
		"past the bound": []byte(strings.Repeat("x", maxTokenFrame+1)),
	} {
		var wrote bytes.Buffer

		rw := struct {
			io.Reader
			io.Writer
		}{strings.NewReader("held\n"), &wrote}

		if _, err := PushToken(t.Context(), rw, doc); err == nil || wrote.Len() != 0 {
			t.Errorf("%s: %v, wrote %d bytes; want a refusal and nothing written", name, err, wrote.Len())
		}
	}
}

// THE TOKEN'S PATH IS ONE SPELLING, below the store's root, apart from the set it holds.
func TestTheTokensPathIsBelowTheRootApartFromTheSet(t *testing.T) {
	t.Parallel()

	if got, want := TokenPath("/run/billet/secrets"), "/run/billet/secrets/token/repository-token"; got != want {
		t.Errorf("TokenPath = %s, want %s", got, want)
	}

	// "set" is the held set's directory (store_linux.go's setName).
	if filepath.Base(filepath.Dir(TokenPath("/r"))) == "set" {
		t.Error("the token is held inside the set, which every set's swap replaces")
	}
}
