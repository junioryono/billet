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
		{State: StateUnreadable, Reason: "x", Kind: KindOther},
		{State: StateHeld, Kind: KindConvergeGuard, Failure: "made up"},
		{State: StateHeld, Kind: KindLegacyRole, RolloutID: "r1"},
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

	if got, want := c.Describe(), "a billet host-upgrade transaction kept the host's upgrade claim "+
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

// WHAT REFUSES IS WHAT THE HOST REFUSES UNTIL SOMEBODY ACTS: a transaction kept
// at any step but one that never staged, a pointer the role resumes from, and a
// shape billet does not write; never a converge's guard, a transaction that
// never staged (the host's next upgrade abandons it), nor a claim not held.
func TestAClaimRefusesOnlyWhatTheHostRefusesUntilSomebodyActs(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		claim   Claim
		refuses bool
	}{
		{Claim{State: StateHeld, Kind: KindHostUpgrade, Step: "rolled_back", Failure: "x"}, true},
		{Claim{State: StateHeld, Kind: KindHostUpgrade, Step: "staged"}, true},
		{Claim{State: StateHeld, Kind: KindUnpublishedGuard}, true},
		{Claim{State: StateHeld, Kind: KindGuardedTransaction}, false},
		{Claim{State: StateHeld, Kind: KindHostUpgrade, Reason: "no journal"}, true},
		{Claim{State: StateHeld, Kind: KindLegacyRole}, true},
		{Claim{State: StateHeld, Kind: KindOther}, true},
		{Claim{State: StateHeld, Kind: KindHostUpgrade, Step: "claimed"}, false},
		{Claim{State: StateHeld, Kind: KindHostUpgrade, Step: "claimed", Failure: "the download failed"}, false},
		{Claim{State: StateHeld, Kind: KindHostUpgrade, Step: "claimed", Reason: "its journal is not the host's"}, true},
		{Claim{State: StateHeld, Kind: KindConvergeGuard}, false},
		{Claim{State: StateNone}, false},
		{Claim{State: StateUnreadable, Reason: "x"}, false},
		{Claim{}, false},
	} {
		if got := tc.claim.Refuses(); got != tc.refuses {
			t.Errorf("%+v refuses = %v, want %v", tc.claim, got, tc.refuses)
		}
	}
}

// A NODE'S TEXT MOVES NO TERMINAL: every control character in what a person reads
// is written as an escape, and the sentence stays one line.
func TestAClaimsTextIsEscaped(t *testing.T) {
	t.Parallel()

	c := Claim{State: StateHeld, Kind: KindHostUpgrade, Step: "rolled_back",
		Failure: "first line\nsecond\x1b[2Jline\u009b"}

	got := c.Describe()
	if strings.ContainsAny(got, "\n\x1b\u009b") || !strings.Contains(got, `first line\nsecond\x1b[2Jline\x9b`) {
		t.Errorf("Describe() = %q, want every control character escaped", got)
	}

	if got := (Claim{State: StateUnreadable, Reason: "a\rb"}).Describe(); strings.Contains(got, "\r") {
		t.Errorf("an unreadable claim's reason is not escaped: %q", got)
	}

	// A BIDI OVERRIDE AND A LINE SEPARATOR reorder or split the line.
	if got := (Claim{State: StateUnreadable, Reason: "a\u202eb\u2028c"}).Describe(); strings.ContainsAny(got,
		"\u202e\u2028") || !strings.Contains(got, `a\u202eb\u2028c`) {
		t.Errorf("a format control in a reason is not escaped: %q", got)
	}
}

// A TRANSACTION STILL RUNNING IS NOT CALLED KEPT, nor is anybody told to resume
// one that needs nothing; the role's pointer is never to be removed by hand, and
// a shape billet does not write is never said to be removable.
func TestARemedyNamesOnlyWhatIsSafe(t *testing.T) {
	t.Parallel()

	running := Claim{State: StateHeld, Kind: KindHostUpgrade, Step: "staged"}
	if got := running.Describe(); strings.Contains(got, "kept") || !strings.Contains(got, "running or interrupted") {
		t.Errorf("a transaction without a failure is described as %q", got)
	}

	if got := running.Remedy("epyc-1"); !strings.Contains(got, "once no updater is running it") {
		t.Errorf("the remedy for a transaction that may be running is %q", got)
	}

	if got := (Claim{State: StateHeld, Kind: KindHostUpgrade, Step: "claimed"}).Remedy("epyc-1"); strings.Contains(got,
		"--resume") {
		t.Errorf("a transaction that never staged is to be resumed: %q", got)
	}

	if got := (Claim{State: StateHeld, Kind: KindLegacyRole}).Remedy("epyc-1"); !strings.Contains(got,
		"never remove the pointer by hand") || !strings.Contains(got, "converge epyc-1 again") {
		t.Errorf("the role's pointer's remedy is %q", got)
	}

	if got := (Claim{State: StateHeld, Kind: KindOther}).Remedy("epyc-1"); strings.Contains(got, "remove it") {
		t.Errorf("a shape billet does not write is said to be removable: %q", got)
	}

	if got := (Claim{State: StateHeld, Kind: KindUnpublishedGuard}).Remedy("epyc-1"); !strings.Contains(got,
		"`billet converge-guard recover --unpublished`") {
		t.Errorf("an unpublished guard's remedy is %q", got)
	}

	// A RETRY ONLY WHERE ONE APPLIES: no rollout may name the host, and a host the
	// rollout is still moving takes none, so the host's part says nothing of one.
	if got := running.Remedy("epyc-1"); !strings.Contains(got, "if a rollout here holds epyc-1 rolled back or blocked") {
		t.Errorf("the remedy prescribes a retry where none applies: %q", got)
	}

	if got := running.HostRemedy("epyc-1"); strings.Contains(got, "retry") || got == "" {
		t.Errorf("the host's part of the remedy is %q", got)
	}

	if got := (Claim{State: StateHeld, Kind: KindGuardedTransaction}).HostRemedy("epyc-1"); !strings.Contains(got,
		"--recover-from OLD --old-driver-stopped") || !strings.Contains(got, "never remove the pointer by hand") {
		t.Errorf("a guarded transaction's remedy is %q", got)
	}
}
