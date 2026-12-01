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

// A RESERVATION OUTSTANDING ACROSS A NEW WINDOW gives nothing back to it: the new
// window's charges, the person's and everyone's, stay charged.
func TestAReservationGivesNothingBackToALaterWindow(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	o := NewSecretOps(nil, func() time.Time { return now })
	p := secretPerson{ID: 1001, Login: "octocat"}

	old, err := o.ask(p, 100)
	if err != nil {
		t.Fatalf("ask: %v", err)
	}

	now = now.Add(time.Hour)

	if _, err := o.ask(p, readsPerHour); err != nil {
		t.Fatalf("the new window's charge: %v", err)
	}

	o.refund(old, 100)

	if _, err := o.ask(p, 1); err == nil {
		t.Error("an old reservation's refund was given to the person's new window")
	}

	// TWO OTHERS SPEND THE REST OF EVERYONE'S WINDOW: 200 and 100 of its 500.
	other, third := secretPerson{ID: 2002, Login: "hubot"}, secretPerson{ID: 3003, Login: "monalisa"}

	if _, err := o.ask(other, readsPerHour); err != nil {
		t.Fatalf("another's charge: %v", err)
	}

	if _, err := o.ask(third, allReadsPerHour-2*readsPerHour); err != nil {
		t.Fatalf("a third's charge: %v", err)
	}

	if _, err := o.ask(third, 1); err == nil {
		t.Error("an old reservation's refund was given to everyone's new window")
	}
}
