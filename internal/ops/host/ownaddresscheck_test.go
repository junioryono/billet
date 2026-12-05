package host

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/egress"
)

// stagedOwn is a node's own addresses as a test says them.
type stagedOwn struct {
	recorded []egress.OwnAddressSeen
	readErr  error
	answer   netip.Addr
	askErr   error
	asked    int
}

func (s *stagedOwn) Recorded() ([]egress.OwnAddressSeen, error) { return s.recorded, s.readErr }

func (s *stagedOwn) Ask(context.Context) (netip.Addr, error) {
	s.asked++

	return s.answer, s.askErr
}

// THE CHECK COUNTS A NODE'S OWN ADDRESSES AND NEVER NAMES ONE UNLESS ASKED (#1437): what it holds,
// when the newest was learned, that more than one is held, none learned, a record it cannot read,
// whether its probe answers and whether that answer is held; the addresses only with
// --show-address; and no probe while the network is skipped.
func TestTheCheckCountsAndNeverNamesANodesOwnAddress(t *testing.T) {
	t.Parallel()

	learned := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	two := []egress.OwnAddressSeen{
		{Address: netip.MustParseAddr("203.0.113.7"), LastSeen: learned},
		{Address: netip.MustParseAddr("198.51.100.20"), LastSeen: learned.Add(-time.Hour)},
	}

	for _, tc := range []struct {
		name        string
		own         stagedOwn
		show, skip  bool
		says        []string
		asked       bool
		namesAnswer bool
	}{
		{"two held, the answer among them", stagedOwn{recorded: two, answer: netip.MustParseAddr("203.0.113.7")}, false, false,
			[]string{"2 in the node's record, the newest recorded at 2026-12-04T12:00:00Z", "more than one is held",
				"which the record holds"}, true, false},
		{"one held, a new answer", stagedOwn{recorded: two[:1], answer: netip.MustParseAddr("203.0.113.99")}, false, false,
			[]string{"1 in the node's record", "its record does not hold; the node adds it when its own probe answers it"}, true, false},
		{"none learned", stagedOwn{askErr: egress.ErrOwnAddressUnknown}, false, false,
			[]string{"NONE RECORDED", "starts no workspace, at any level, and no browser session", "its probe did not answer"}, true, false},
		{"an unreadable record", stagedOwn{readErr: errors.New("the record is not one this billet writes"),
			answer: netip.MustParseAddr("203.0.113.7")}, false, false,
			[]string{"COULD NOT TELL", "not one this billet writes", "whether the record holds it could not be told"},
			true, false},
		{"the network skipped", stagedOwn{recorded: two}, false, true, []string{"2 in the node's record"}, false, false},
		{"shown", stagedOwn{recorded: two, answer: netip.MustParseAddr("203.0.113.7")}, true, false,
			[]string{"203.0.113.7, recorded at 2026-12-04T12:00:00Z", "198.51.100.20, recorded at 2026-12-04T11:00:00Z",
				"the probe answers 203.0.113.7"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var out strings.Builder

			own := tc.own
			reportOwnAddressFrom(t.Context(), cli.Env{Stdout: &out}, &own, tc.show, tc.skip)

			said := out.String()
			for _, want := range tc.says {
				if !strings.Contains(said, want) {
					t.Errorf("the check does not say %q:\n%s", want, said)
				}
			}

			// WHAT THE RECORD HOLDS, never a claim of what the running node refuses, which it may have
			// aged out since the record was last written.
			if strings.Contains(said, "refused to every workspace") {
				t.Errorf("the check claims what the running node refuses:\n%s", said)
			}

			if !tc.show && (strings.Contains(said, "203.0.113") || strings.Contains(said, "198.51.100")) {
				t.Errorf("the check names an address unasked:\n%s", said)
			}

			if (own.asked == 1) != tc.asked || own.asked > 1 {
				t.Errorf("the probe was asked %d times, want asked %v", own.asked, tc.asked)
			}

			if tc.own.readErr != nil && strings.Contains(said, "does not hold") {
				t.Errorf("with its record unread the check says the answer is not held:\n%s", said)
			}

			if strings.Contains(said, "the probe answers 203.0.113.7") != tc.namesAnswer {
				t.Errorf("the check names the probe's answer: %v, want %v:\n%s", !tc.namesAnswer, tc.namesAnswer, said)
			}
		})
	}
}
