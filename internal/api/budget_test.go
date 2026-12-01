package api

import (
	"testing"
	"time"
)

// A REFUND IS GIVEN BACK WHERE IT WAS TAKEN: a charge taken in one window and given
// back after another began gives nothing back to the new one, which others spend.
func TestARefundIsGivenBackInTheWindowItWasTaken(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	b := perPerson{now: func() time.Time { return now }, span: time.Hour, limit: 10}

	taken, ok := b.takeN("a", 8)
	if !ok {
		t.Fatal("the first charge was refused")
	}

	// THE SAME WINDOW: given back, and spent again.
	b.give("a", 8, taken)

	if _, ok := b.takeN("a", 10); !ok {
		t.Error("a refund in its own window was not given back")
	}

	// ANOTHER WINDOW: a charge from the last is given back to nothing.
	stale, _ := b.takeN("b", 0)
	now = now.Add(time.Hour)

	if _, ok := b.takeN("b", 10); !ok {
		t.Fatal("the new window refused its first charge")
	}

	b.give("b", 10, stale)

	if _, ok := b.takeN("b", 1); ok {
		t.Error("a refund from the last window was given to this one")
	}
}
