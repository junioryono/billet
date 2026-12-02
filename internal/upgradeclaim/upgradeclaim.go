// Package upgradeclaim is the words a host's upgrade claim is described in, as
// its node reports it and the control plane keeps it (#1256).
//
// A host claims itself for an upgrade with one name under its upgrade root, and
// keeps the claim when a transaction is cordoned: a rollback that could not be
// proved leaves it, and every later upgrade is refused until a person runs
// `billet host-upgrade --resume` there. Only the host can see that, so its node
// reads the claim and reports it, and a rollout reads the report: it shows the
// claim with the command that clears it and refuses a retry the host would
// refuse.
//
// A REPORT DECIDES NOTHING ON THE HOST, and a controller reads it in the safe
// direction only: a claim reported held refuses a retry at the controller, and a
// claim not reported, or reported unreadable, leaves the host to refuse for
// itself as it always has.
//
// A LEAF: the standard library alone, so the node, the plane, the ledger's
// readers and the operator's commands share it without depending on each other.
package upgradeclaim

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ActivePointer is the claim's name under the upgrade root.
const ActivePointer = "active"

// RootFor is the upgrade root on a platform: the recovery journals, the claim,
// the decision mark and the transaction lock, under a directory the updater can
// write as the account it runs as, root on Linux and the operator on a Mac.
func RootFor(goos string) string {
	if goos == "darwin" {
		return "/usr/local/var/lib/billet/upgrades"
	}

	return "/var/lib/billet/upgrades"
}

// State is what a node said about its host's claim.
type State string

const (
	// StateUnknown is a claim nobody reported: a node below the wire that carries
	// the report, or one that has not reported since it registered. The zero
	// value, and it holds nothing back.
	StateUnknown State = ""
	// StateNone is a host with no claim.
	StateNone State = "none"
	// StateHeld is a host whose upgrade root is claimed.
	StateHeld State = "held"
	// StateUnreadable is a node that could not read its host's claim.
	StateUnreadable State = "unreadable"
)

// Kind is what holds a claim.
type Kind string

const (
	// KindHostUpgrade is a `billet host-upgrade` transaction's claim, a link to
	// its recovery directory.
	KindHostUpgrade Kind = "host-upgrade"
	// KindConvergeGuard is a converge's guard, a directory with its record.
	KindConvergeGuard Kind = "converge-guard"
	// KindUnpublishedGuard is a guard's directory without its record: a hold
	// that never returned from its publication, which the host refuses until
	// `billet converge-guard recover --unpublished` removes it.
	KindUnpublishedGuard Kind = "unpublished-guard"
	// KindGuardedTransaction is a guard holding the role's pointer: a converge
	// upgrading the binary, which publishes the pointer inside its live guard, or
	// one that stopped mid-transaction, which the next converge's driver takes
	// over once the old one is stopped; nothing here tells them apart.
	KindGuardedTransaction Kind = "guarded-transaction"
	// KindLegacyRole is the Ansible role's pointer from before the guard, a file.
	KindLegacyRole Kind = "legacy-role"
	// KindOther is a claim of a shape billet does not write.
	KindOther Kind = "other"
)

// Claim is one host's upgrade claim as its node read it.
type Claim struct {
	State State `json:"state"`
	Kind  Kind  `json:"kind,omitempty"`
	// Dir is the recovery directory a transaction's claim names.
	Dir string `json:"dir,omitempty"`
	// Step, Failure, RolloutID, FromVersion and ToVersion are the transaction's
	// journal's, empty for any other kind or a journal that could not be read.
	Step        string `json:"step,omitempty"`
	Failure     string `json:"failure,omitempty"`
	RolloutID   string `json:"rollout_id,omitempty"`
	FromVersion string `json:"from_version,omitempty"`
	ToVersion   string `json:"to_version,omitempty"`
	// Reason says why a claim, or its journal, could not be read.
	Reason string `json:"reason,omitempty"`
}

// The bounds a reported claim is cut to: a failure keeps its head, where a
// probe's refusal leads (#1255), and every other field is a word, a version, an
// id or a path.
const (
	MaxFailure = 2048
	MaxField   = 512
)

// cutMark ends a field that was cut.
const cutMark = " [cut]"

// Held reports whether the host's upgrade root is claimed.
func (c Claim) Held() bool { return c.State == StateHeld }

// Refuses reports whether the host refuses every upgrade for this claim until
// somebody acts, so that a controller refuses a retry and holds back a dispatch
// for it. A held claim does, but for two the host or its owner releases by
// itself: a published converge's guard, with or without the role's pointer
// (a running converge holds both shapes, and the host's own refusal of a
// dispatch names who holds it); and a transaction's claim whose journal
// says step claimed, an updater that stopped before it staged anything, which
// the host's next upgrade abandons and replaces whatever else the journal says
// (abandonUntouchedClaim in internal/ops/host reads the step alone), so holding
// the dispatch back would wedge the host until a person resumed what needs no
// resume.
func (c Claim) Refuses() bool {
	switch {
	case c.State != StateHeld, c.Kind == KindConvergeGuard, c.Kind == KindGuardedTransaction:
		return false
	case c.Kind == KindHostUpgrade && c.Step == stepClaimed && c.Reason == "":
		return false
	}

	return true
}

// stepClaimed is hostupgrade.StepClaimed, the step a transaction's journal is
// written at before anything is staged.
const stepClaimed = "claimed"

// Bounded is the claim with every field cut to its bound at a rune boundary,
// and made valid UTF-8, so a report always fits what the plane accepts.
func (c Claim) Bounded() Claim {
	c.Dir = cut(c.Dir, MaxField)
	c.Step = cut(c.Step, MaxField)
	c.Failure = cut(c.Failure, MaxFailure)
	c.RolloutID = cut(c.RolloutID, MaxField)
	c.FromVersion = cut(c.FromVersion, MaxField)
	c.ToVersion = cut(c.ToVersion, MaxField)
	c.Reason = cut(c.Reason, MaxField)

	return c
}

// cut keeps s whole when it fits max bytes, and otherwise its head and cutMark
// within max, at a rune boundary; either way valid UTF-8.
func cut(s string, limit int) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= limit {
		return s
	}

	head := s[:limit-len(cutMark)]
	for !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}

	return head + cutMark
}

// ErrInvalid is a claim no node of this release would report.
var ErrInvalid = errors.New("upgradeclaim: not a claim a node reports")

// Valid refuses a claim with a state or a kind this release does not know, a
// field past its bound, or fields its state and kind do not carry.
func (c Claim) Valid() error {
	switch c.State {
	case StateNone:
		if c != (Claim{State: StateNone}) {
			return fmt.Errorf("%w: a host with no claim carries nothing else", ErrInvalid)
		}

		return nil
	case StateUnreadable:
		if c.Reason == "" || c != (Claim{State: StateUnreadable, Reason: c.Reason}) {
			return fmt.Errorf("%w: an unreadable claim says why, and nothing else", ErrInvalid)
		}
	case StateHeld:
		switch c.Kind {
		case KindHostUpgrade:
		case KindConvergeGuard, KindUnpublishedGuard, KindGuardedTransaction, KindLegacyRole, KindOther:
			if c != (Claim{State: StateHeld, Kind: c.Kind}) {
				return fmt.Errorf("%w: a claim of kind %s carries no transaction's fields", ErrInvalid, c.Kind)
			}

			return nil
		default:
			return fmt.Errorf("%w: kind %q", ErrInvalid, c.Kind)
		}
	default:
		return fmt.Errorf("%w: state %q", ErrInvalid, c.State)
	}

	if len(c.Failure) > MaxFailure {
		return fmt.Errorf("%w: a failure of %d bytes, past %d", ErrInvalid, len(c.Failure), MaxFailure)
	}

	for _, field := range []string{c.Dir, c.Step, c.RolloutID, c.FromVersion, c.ToVersion, c.Reason} {
		if len(field) > MaxField {
			return fmt.Errorf("%w: a field of %d bytes, past %d", ErrInvalid, len(field), MaxField)
		}
	}

	for _, field := range []string{c.Dir, c.Step, c.Failure, c.RolloutID, c.FromVersion, c.ToVersion, c.Reason} {
		if !utf8.ValidString(field) {
			return fmt.Errorf("%w: a field that is not UTF-8", ErrInvalid)
		}
	}

	return nil
}

// Encode is the claim as the ledger keeps it; the unknown claim is empty.
func Encode(c Claim) (string, error) {
	if c.State == StateUnknown {
		return "", nil
	}

	if err := c.Valid(); err != nil {
		return "", err
	}

	body, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("upgradeclaim: render the claim: %w", err)
	}

	return string(body), nil
}

// Decode reads a claim the ledger keeps; empty is the unknown claim. A claim
// this release cannot read is an error, never a host with no claim.
func Decode(s string) (Claim, error) {
	if s == "" {
		return Claim{}, nil
	}

	var c Claim
	if err := json.Unmarshal([]byte(s), &c); err != nil {
		return Claim{}, fmt.Errorf("upgradeclaim: read a kept claim: %w", err)
	}

	if err := c.Valid(); err != nil {
		return Claim{}, err
	}

	return c, nil
}

// Describe says what holds the claim, in a sentence an operator reads, with the
// node's text escaped so none of it can move a terminal.
func (c Claim) Describe() string {
	switch c.State {
	case StateNone:
		return "no upgrade claim"
	case StateUnreadable:
		return "its node could not read the host's upgrade claim: " + visible(c.Reason)
	case StateHeld:
	default:
		return "its node has not reported the host's upgrade claim"
	}

	switch c.Kind {
	case KindHostUpgrade:
		var b strings.Builder

		// KEPT ONLY AFTER A FAILURE: without one the claim is a transaction still
		// running, or one interrupted, and nothing here can tell which.
		if c.Failure != "" {
			b.WriteString("a billet host-upgrade transaction kept the host's upgrade claim")
		} else {
			b.WriteString("a billet host-upgrade transaction, running or interrupted, holds the host's " +
				"upgrade claim")
		}

		if c.ToVersion != "" {
			fmt.Fprintf(&b, " (%s to %s", visible(orUnknown(c.FromVersion)), visible(c.ToVersion))
			if c.RolloutID != "" {
				fmt.Fprintf(&b, ", rollout %s", visible(c.RolloutID))
			}

			b.WriteString(")")
		}

		if c.Step != "" {
			fmt.Fprintf(&b, " at step %s", visible(c.Step))
		}

		if c.Dir != "" {
			fmt.Fprintf(&b, " in %s", visible(c.Dir))
		}

		switch {
		case c.Failure != "":
			fmt.Fprintf(&b, ", after: %s", visible(c.Failure))
		case c.Reason != "":
			fmt.Fprintf(&b, "; its journal could not be read: %s", visible(c.Reason))
		}

		return b.String()
	case KindConvergeGuard:
		return "a converge's guard holds the host's upgrade claim"
	case KindUnpublishedGuard:
		return "a converge's guard that never finished its publication holds the host's upgrade claim"
	case KindGuardedTransaction:
		return "a converge's guard holds the role's transaction, running or interrupted, and with it the " +
			"host's upgrade claim"
	case KindLegacyRole:
		return "the Ansible role's interrupted transaction holds the host's upgrade claim"
	}

	return "something billet does not write holds the host's upgrade claim"
}

// visible is s with every control character written as an escape, so a node's
// text is one line that moves no terminal.
func visible(s string) string {
	var b strings.Builder

	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || (r >= 0x7f && r < 0xa0):
			fmt.Fprintf(&b, `\x%02x`, r)
		case unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp):
			// A BIDI OVERRIDE OR A LINE SEPARATOR reorders or splits the line.
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}

	return b.String()
}

// Remedy is what clears the claim, for a host named node, in a sentence that
// names the commands: HostRemedy, and then a retry here where one applies.
func (c Claim) Remedy(node string) string {
	host := c.HostRemedy(node)
	if host == "" || !c.Refuses() {
		return host
	}

	return host + fmt.Sprintf("; then, if a rollout here holds %s rolled back or blocked, `billet rollout "+
		"retry %s` moves it again", node, node)
}

// HostRemedy is what clears the claim on the host itself, without the retry
// that follows here: for a host the open rollout is still moving, whose phase
// takes no retry.
func (c Claim) HostRemedy(node string) string {
	if !c.Held() {
		return ""
	}

	switch c.Kind {
	case KindHostUpgrade:
		if !c.Refuses() {
			return fmt.Sprintf("none once its updater has exited: %s's next upgrade abandons a transaction "+
				"that never staged and starts its own", node)
		}

		if c.Dir == "" && c.Reason != "" {
			return fmt.Sprintf("on %s, read the claim with `billet host-upgrade --status` and `billet release "+
				"inspect`: billet did not write a claim that points there, and nothing here says what may "+
				"be done with it", node)
		}

		return fmt.Sprintf("on %s, as the account that runs its upgrades (root on Linux), run "+
			"`billet host-upgrade --status` to read the transaction; once no updater is running it, "+
			"`billet host-upgrade --resume` finishes or unwinds it and releases the claim", node)
	case KindConvergeGuard:
		return fmt.Sprintf("the converge that holds %s releases its guard when it ends; "+
			"`billet converge-guard status` on that host names it", node)
	case KindUnpublishedGuard:
		return fmt.Sprintf("on %s, once no converge is running there, `billet converge-guard recover "+
			"--unpublished` removes the guard", node)
	case KindGuardedTransaction:
		return fmt.Sprintf("on %s, `billet converge-guard status` names the converge that holds it; once no "+
			"converge is running there and its driver is stopped, the next converge takes the guard over (`billet converge-guard hold --holder "+
			"NEW --recover-from OLD --old-driver-stopped`) and the role's recovery finishes or unwinds the "+
			"transaction; never remove the pointer by hand", node)
	case KindLegacyRole:
		return fmt.Sprintf("converge %s again with the Ansible role, which resumes the interrupted "+
			"transaction from its pointer and releases it; never remove the pointer by hand, since it "+
			"is how the role finds what it stopped", node)
	}

	return fmt.Sprintf("on %s, read what claims its upgrade root (`billet release inspect`) and find "+
		"who made it: billet did not, and nothing here says it may be removed", node)
}

func orUnknown(s string) string {
	if s == "" {
		return "an unrecorded release"
	}

	return s
}
