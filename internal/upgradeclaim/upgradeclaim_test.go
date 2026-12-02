package upgradeclaim

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

// A CLAIM ROUND-TRIPS THROUGH THE LEDGER'S ENCODING, the unknown claim is the
// empty string both ways, and a claim this release would not report is refused
// on the way in and on the way out.
func TestAClaimIsKeptAsItWasReported(t *testing.T) {
	t.Parallel()

	held := Claim{State: StateHeld, Kind: KindHostUpgrade, Dir: "/var/lib/billet/upgrades/upgrade-1",
		Step: "rolled_back", Failure: "the node did not start", RolloutID: "r1", FromVersion: "v0.53.0",
		ToVersion: "v0.54.0"}

	for _, c := range []Claim{held, {State: StateNone}, {State: StateUnreadable, Reason: "permission denied"},
		{State: StateHeld, Kind: KindConvergeGuard}} {
		encoded, err := Encode(c)
		if err != nil {
			t.Fatalf("Encode(%+v): %v", c, err)
		}

		got, err := Decode(encoded)
		if err != nil || got != c {
			t.Fatalf("Decode(Encode(%+v)) = %+v, %v", c, got, err)
		}
	}

	if encoded, err := Encode(Claim{}); encoded != "" || err != nil {
		t.Fatalf("the unknown claim encodes as %q, %v", encoded, err)
	}

	if got, err := Decode(""); got != (Claim{}) || err != nil {
		t.Fatalf("empty decodes as %+v, %v", got, err)
	}

	for _, bad := range []Claim{
		{State: "maybe"},
		{State: StateHeld, Kind: "a kind nobody writes"},
		{State: StateNone, Step: "rolled_back"},
		{State: StateUnreadable},
		{State: StateHeld, Kind: KindHostUpgrade, Failure: strings.Repeat("x", MaxFailure+1)},
		{State: StateHeld, Kind: KindHostUpgrade, Dir: strings.Repeat("d", MaxField+1)},
		{State: StateHeld, Kind: KindHostUpgrade, Step: "\xff"},
	} {
		if _, err := Encode(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("Encode(%+v) = %v, want ErrInvalid", bad, err)
		}
	}

	if _, err := Decode(`{"state":"maybe"}`); !errors.Is(err, ErrInvalid) {
		t.Errorf("a kept claim of an unknown state decoded: %v", err)
	}

	if _, err := Decode(`not json`); err == nil {
		t.Error("a kept claim that is not JSON decoded")
	}
}

// BOUNDED, A REPORT ALWAYS FITS WHAT THE PLANE TAKES: each field cut at a rune
// boundary, marked, and valid UTF-8, and a field that fits untouched.
func TestABoundedClaimIsValid(t *testing.T) {
	t.Parallel()

	c := Claim{State: StateHeld, Kind: KindHostUpgrade,
		Failure: strings.Repeat("é", MaxFailure), Dir: strings.Repeat("ü", MaxField), Step: "\xffrolled_back"}.Bounded()

	if err := c.Valid(); err != nil {
		t.Fatalf("a bounded claim is not valid: %v", err)
	}

	if !strings.HasSuffix(c.Failure, cutMark) || len(c.Failure) > MaxFailure || !utf8.ValidString(c.Failure) {
		t.Errorf("the failure was not cut whole and marked: %d bytes, ends %q", len(c.Failure),
			c.Failure[len(c.Failure)-10:])
	}

	if c.Step != "�rolled_back" {
		t.Errorf("the step is %q", c.Step)
	}

	if short := (Claim{Failure: "short"}).Bounded(); short.Failure != "short" {
		t.Errorf("a failure that fits was changed: %q", short.Failure)
	}
}

// WHAT A PERSON READS names the transaction, its step and its failure, and the
// remedy names the commands that clear it; a claim that is not held has none.
func TestAKeptClaimSaysWhatHoldsItAndWhatClearsIt(t *testing.T) {
	t.Parallel()

	c := Claim{State: StateHeld, Kind: KindHostUpgrade, Dir: "/var/lib/billet/upgrades/upgrade-1",
		Step: "rolled_back", Failure: "the node did not start", RolloutID: "r1", FromVersion: "v0.53.0",
		ToVersion: "v0.54.0"}

	if got, want := c.Describe(), "a billet host-upgrade transaction keeps the host's upgrade claim "+
		"(v0.53.0 to v0.54.0, rollout r1) at step rolled_back in /var/lib/billet/upgrades/upgrade-1, "+
		"after: the node did not start"; got != want {
		t.Errorf("Describe() = %q, want %q", got, want)
	}

	for _, says := range []string{"on epyc-1", "`billet host-upgrade --status`", "`billet host-upgrade --resume`",
		"`billet rollout retry epyc-1`"} {
		if !strings.Contains(c.Remedy("epyc-1"), says) {
			t.Errorf("the remedy does not say %q: %s", says, c.Remedy("epyc-1"))
		}
	}

	if guard := (Claim{State: StateHeld, Kind: KindConvergeGuard}).Remedy("epyc-1"); !strings.Contains(guard,
		"`billet converge-guard status`") {
		t.Errorf("a guard's remedy is %q", guard)
	}

	for _, c := range []Claim{{}, {State: StateNone}, {State: StateUnreadable, Reason: "x"}} {
		if c.Remedy("epyc-1") != "" || c.Held() {
			t.Errorf("a claim that is not held has a remedy or reads held: %+v", c)
		}
	}
}

// THE ROOT IS THE ONE billet host-upgrade CLAIMS on each platform.
func TestTheUpgradeRootIsThePlatforms(t *testing.T) {
	t.Parallel()

	if got := RootFor("linux"); got != "/var/lib/billet/upgrades" {
		t.Errorf("linux: %s", got)
	}

	if got := RootFor("darwin"); got != "/usr/local/var/lib/billet/upgrades" {
		t.Errorf("darwin: %s", got)
	}
}
