// Package guesthold is the hold a golden's guest waits at for its capture, and the
// barrier and release a restored fork waits for (ADR-017): `billet guest hold`, run by
// the guest's agent before it reads anything per-lease, and the node's half that asks.
//
// THE PROTOCOL IS LINES ON VSOCK, which a node reaches through the VMM's own socket and
// nothing on any network can. The guest answers every connection "held"; the node,
// holding a capture, reads that and pauses the guest. A restore of the golden reads it
// again from the fork and writes "unique" and its own time; the fork, still held, makes
// itself unique (#938) and answers "unique" and the digests of its new identity, or
// "not-unique" and why; only then does the node write "release" and read "released",
// and the agent goes on to read the fork's own metadata. A connection the snapshot cut
// is the guest back at accept, so a fork always answers a new one.
//
// NO FORK IS RELEASED UNPROVED: a guest told "release" before it proved itself unique
// stays held, so a node that never asks, an older one among them, never runs a fork
// that holds the golden's identity. A golden running a service the guest cannot
// classify answers "unfit" instead of "held", and is never captured.
//
// A RELEASE IS ANSWERED POSITIVELY, EVEN WHEN ITS ANSWER IS LOST. Once released, the
// guest hands its listener to a process of its own that answers every connection
// "released" for a while (ServeReleased), so a node that missed the first "released"
// asks again and hears it, and never has to read a guest that stopped listening as one
// that was released.
//
// WHAT THE GUEST SAYS DECIDES NOTHING BUT ITSELF. A guest that answers "held" when it
// is not is a golden that holds what it ran, which is why only a trusted guest is
// captured; a node never acts on any other word, and never quotes one.
//
// A leaf: the standard library, and x/sys/unix for the guest's listener.
package guesthold

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Port is the vsock port the guest's hold listens on, beside the terminal's 5151.
const Port = 5152

// The words of the protocol, each one line, the first word of it where it carries more.
const (
	Held      = "held"
	Release   = "release"
	Released  = "released"
	Unique    = "unique"
	NotUnique = "not-unique"
	Unfit     = "unfit"
	// Clock asks a fork that proved itself for its clock, and answers with it.
	Clock = "clock"
	// Claim asks a golden build's guest at its hold which application it built (#518):
	// "claimed", its commit and declaration's digest, and "starts", or "unclaimed". A
	// guest whose billet predates it answers nothing and ends the connection, which is
	// unclaimed too; and one that claims without "starts" recorded no declaration its
	// workspaces start their stack from, which is unclaimed as well.
	Claim     = "claim"
	Claimed   = "claimed"
	Unclaimed = "unclaimed"
	// Starts is a claim's word that every workspace restored from the guest starts the
	// application's checkout services from the declaration its build recorded.
	Starts = "starts"
)

// Why a guest is not unique, or cannot be a golden: a closed set, so a node names one
// without quoting the guest.
const (
	// RefusedReseed: the kernel's reseed from the VMGenID notification was not seen.
	RefusedReseed = "reseed"
	// RefusedClock: the clock could not be made current against the node's time.
	RefusedClock = "clock"
	// RefusedIdentity: a per-fork identity could not be regenerated, or came back the
	// golden's.
	RefusedIdentity = "identity"
	// RefusedServices: a service is running that the guest cannot classify as clone-safe
	// or reinitialise, or one that it reinitialises did not come back.
	RefusedServices = "services"
	// RefusedUnsupported: the guest's platform cannot make a fork unique at all.
	RefusedUnsupported = "unsupported"
	// RefusedUnsettled: the guest's boot could not be proved finished, so what it runs
	// cannot be judged.
	RefusedUnsettled = "unsettled"
	// The build of an application's golden (#518), which a golden build's guest says
	// before its hold: its clone, its images or its stack failed (RefusedBuild); a compose
	// service the declaration does not class (RefusedUnclassified); a service not healthy
	// in time (RefusedUnhealthy); the build past its timeout (RefusedTimedOut); its token
	// never received, or its receiver still running (RefusedToken); a warm service that
	// runs as no fork may (RefusedWarm).
	RefusedBuild        = "build"
	RefusedUnclassified = "unclassified"
	RefusedUnhealthy    = "unhealthy"
	RefusedTimedOut     = "timed-out"
	RefusedToken        = "token"
	RefusedWarm         = "warm"
)

// refusals is the closed set a node reads.
var refusals = map[string]bool{
	RefusedReseed: true, RefusedClock: true, RefusedIdentity: true, RefusedServices: true,
	RefusedUnsupported: true, RefusedUnsettled: true, RefusedBuild: true, RefusedUnclassified: true,
	RefusedUnhealthy: true, RefusedTimedOut: true, RefusedToken: true, RefusedWarm: true,
}

// maxLine bounds a line either end reads: the other end is not trusted to stop. A
// fork's proof is its longest, a word, four digests and its barrier's revision.
const maxLine = 128

// ClockTolerance is how far a fork's clock may be from its node's when its proof
// arrives: the guest reads its clock as it writes the proof, so the gap is the line's
// passage, microseconds over vsock, plus whatever delayed it, which only makes a
// correct clock look slow, and a refusal is the safe side of that.
const ClockTolerance = time.Second

// BarrierRevision is what the barrier this guest runs proves, carried in every proof: a
// golden runs the barrier of the billet it was captured with, in its memory, so a node
// tells a barrier that proves less than it requires (MinBarrierRevision) only by what
// the guest says. Raised whenever the barrier comes to prove more, or the guest's billet
// comes to do more a node must know of before it is released: 2, its receiver of a
// workspace's secrets (ReceivesSecrets); 3, its agent's clone of a new workspace's
// repository and the service that says what became of it (ClonesCheckout); 4, that
// receiver mounting its owner's home (ReceivesHome); 5, its checkout service's hold, and
// its agent's copy of a fork's view (ForksCheckout); 6, that receiver holding the
// workspace's repository token, and git's helper reading it there (ReceivesToken); 7, its
// start asking its coding agent a scheduled run's prompt (TakesAgentTask); 8, its barrier
// carrying an application's warm stack across a fork (CarriesWarmStack); 9, its start
// linking the directories its owner's home persists (PersistsHomeDirs); 10, its start
// recording Claude Code's trust of its checkout and giving git its owner's identity
// (RunsUnattended).
const BarrierRevision = 10

// UnattendedRevision is the first revision whose start records Claude Code's trust of its
// checkout (#1520) and gives git its owner's GitHub identity (#1521), so a scheduled run's
// agent neither stops at the folder-trust dialog with nobody there nor fails its first
// commit. A golden captured before gives git no identity, and may not trust its checkout,
// so a scheduled run is refused on it before its fork is released.
const UnattendedRevision = 10

// RunsUnattended reports whether a fork whose barrier ran revision may start a scheduled
// run's agent with nobody at its terminal.
func RunsUnattended(revision int) bool { return revision >= UnattendedRevision }

// PersistRevision is the first revision whose start links each directory its owner's home
// persists from the workspace account's ~ into the home (`billet guest home persist`,
// #1339), reading the list from its metadata (home-persist). A golden captured before reads
// no such key, so its workspace keeps every such directory on its own disk: started all the
// same, and said.
const PersistRevision = 9

// PersistsHomeDirs reports whether a fork whose barrier ran revision links its home's
// persisted directories.
func PersistsHomeDirs(revision int) bool { return revision >= PersistRevision }

// WarmStackRevision is the first revision whose barrier carries an application's golden's
// warm stack across a fork (#518): its containers kept, each restarted through dockerd
// unless its service keeps its process, the fork released only once each runs on it. No
// node requires it: the barrier travels with the golden's guest, and every earlier one
// refuses a guest running docker.service or a container's scope, so no application's
// golden is captured or released under one (ADR-017).
const WarmStackRevision = 8

// CarriesWarmStack reports whether a fork whose barrier ran revision carried its golden's
// warm stack.
func CarriesWarmStack(revision int) bool { return revision >= WarmStackRevision }

// TaskRevision is the first revision whose guest reads a scheduled run's prompt and
// permission mode from its metadata and starts its coding agent asked it, through
// `billet guest agent exec` (#1321). A golden captured before is the same image's billet
// and start, so it would start its agent asked nothing.
const TaskRevision = 7

// TakesAgentTask reports whether a fork whose barrier ran revision asks its coding agent a
// scheduled run's prompt: one that does not is refused such a start before it is released.
func TakesAgentTask(revision int) bool { return revision >= TaskRevision }

// SecretsRevision is the first revision whose guest starts the receiver of a workspace's
// secrets at the end of its barrier, before it answers its proof (#1008).
const SecretsRevision = 2

// HomesRevision is the first revision whose receiver mounts the owner's home it is handed
// and answers whether it did (#513).
const HomesRevision = 4

// ReceivesSecrets reports whether a fork whose barrier ran revision runs the receiver of
// a workspace's secrets.
func ReceivesSecrets(revision int) bool { return revision >= SecretsRevision }

// ReceivesHome reports whether a fork whose barrier ran revision mounts its owner's home.
func ReceivesHome(revision int) bool { return revision >= HomesRevision }

// CloneRevision is the first revision whose guest's agent clones a new workspace's
// repository into its checkout when its node asks (`checkout-clone`), and runs the
// service that says what became of it (internal/guestclone, #1150).
const CloneRevision = 3

// ClonesCheckout reports whether a fork whose barrier ran revision clones a new
// workspace's repository when asked: one that does not never answers, and its node says
// its golden predates the clone rather than wait on it for good.
func ClonesCheckout(revision int) bool { return revision >= CloneRevision }

// ForkRevision is the first revision whose guest's checkout service holds its checkout
// for a view (guestcheckout's hold), and whose agent copies a fork's view into its
// checkout when its node asks (`checkout-fork`), saying what became of it through the
// clone's service (#1150).
const ForkRevision = 5

// ForksCheckout reports whether a guest whose barrier ran revision holds its checkout for
// a view and copies a fork's view when asked: a source that does not is given no view, and
// a fork that does not is refused, never waited on.
func ForksCheckout(revision int) bool { return revision >= ForkRevision }

// TokenRevision is the first revision whose receiver holds the workspace's repository
// token it is handed, and whose git credential helper reads it there, never from the
// guest's metadata (#1191, ADR-043).
const TokenRevision = 6

// ReceivesToken reports whether a fork whose barrier ran revision holds its repository
// token in its receiver: one that does not reads it from its metadata, which no token
// reaches any more, so its node gives it none.
func ReceivesToken(revision int) bool { return revision >= TokenRevision }

// MinBarrierRevision is the least a node accepts: a fork whose barrier proves less is
// refused for good (RefusedUnsupported), and its golden must be captured again.
const MinBarrierRevision = 1

// clockStep is how far this node's wall clock may move apart from the time that passed
// during a clock exchange before the exchange is taken to bracket nothing.
const clockStep = 100 * time.Millisecond

// ProveBound is the most a fork's barrier may take: the guest gives a connection that
// asked for a proof this long to answer it, rather than a line's bound, and a node
// waits a little longer for it. Measured on ubuntu-01, the reference image's barrier
// took seconds (#938); the rest is a slow guest's margin.
const ProveBound = 2 * time.Minute

// digestLen is the length of each identity digest, in lowercase hexadecimal.
const digestLen = 16

var (
	// ErrNotHeld is a guest that answered with anything but the word expected.
	ErrNotHeld = errors.New("the guest did not answer as a guest at its hold")
	// ErrNotUnique is a fork that said it could not make itself unique. It is final: the
	// fork stays held, and is never released.
	ErrNotUnique = errors.New("the fork could not make itself unique")
	// ErrUnfit is a golden build that said it runs what no fork of it could be made
	// unique from. It is final: it is never captured.
	ErrUnfit = errors.New("the guest cannot be a golden")
	// ErrClaimUnanswered is a guest at its hold that ended the connection before a byte of
	// its claim: a guest whose billet predates the claim answers so, and so does one whose
	// connection was cut there, which the caller tells apart by asking again.
	ErrClaimUnanswered = errors.New("the guest's hold answered no claim")
	// ErrReleasedUnproved is a fork asked to prove itself that was already released,
	// which this node never did before reading a proof. It is final.
	ErrReleasedUnproved = errors.New("the fork was released before it proved itself unique")
)

// RefusalError is a final answer from a guest, with the closed reason it gave.
type RefusalError struct {
	err    error
	Reason string
}

func (e *RefusalError) Error() string { return fmt.Sprintf("%s (%s)", e.err, e.Reason) }

func (e *RefusalError) Unwrap() error { return e.err }

// Final reports whether err is an answer that asking again cannot change.
func Final(err error) bool {
	return errors.Is(err, ErrNotUnique) || errors.Is(err, ErrUnfit) || errors.Is(err, ErrReleasedUnproved)
}

// Identity is what a fork proved it holds of its own: the first 16 hexadecimal digits
// of the sha256 of its machine id, its SSH host keys, its hostname and its Docker
// engine's identity. Each differs from the golden's, which the guest checked; the node
// records them beside the fork, which is how a test tells forks apart.
type Identity struct {
	MachineID, HostKeys, Hostname, Docker string
}

// String is the identity as it is written after "unique".
func (id Identity) String() string {
	return id.MachineID + " " + id.HostKeys + " " + id.Hostname + " " + id.Docker
}

// ParseIdentity reads an identity as String writes it, refusing anything else.
func ParseIdentity(s string) (Identity, error) {
	fields := strings.Split(s, " ")
	if len(fields) != 4 {
		return Identity{}, errors.New("guesthold: an identity is four digests")
	}

	for _, f := range fields {
		if !isDigest(f) {
			return Identity{}, errors.New("guesthold: an identity's digest is 16 lowercase hexadecimal digits")
		}
	}

	return Identity{MachineID: fields[0], HostKeys: fields[1], Hostname: fields[2], Docker: fields[3]}, nil
}

func isDigest(s string) bool {
	if len(s) != digestLen {
		return false
	}

	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// refusalOf is a final answer's reason, one of the closed set, or "unknown".
func refusalOf(err error, reason string) error {
	if !refusals[reason] {
		reason = "unknown"
	}

	return &RefusalError{err: err, Reason: reason}
}

// ReadLine reads one line of at most maxLine bytes, without its newline.
func ReadLine(r *bufio.Reader) (string, error) {
	var line []byte

	for len(line) <= maxLine {
		b, err := r.ReadByte()

		// A LINE CUT SHORT IS NOT A STREAM THAT ENDED: only one that ended before any byte of
		// it is io.EOF, which an asker may read as a guest that said nothing.
		if errors.Is(err, io.EOF) && len(line) > 0 {
			return "", io.ErrUnexpectedEOF
		}

		if err != nil {
			return "", err
		}

		if b == '\n' {
			return string(line), nil
		}

		line = append(line, b)
	}

	return "", fmt.Errorf("guesthold: a line longer than %d bytes", maxLine)
}

// Expect reads one line and refuses it unless it is want.
func Expect(r *bufio.Reader, want string) error {
	got, err := ReadLine(r)
	if err != nil {
		return fmt.Errorf("guesthold: read %q: %w", want, err)
	}

	if got != want {
		// NEVER QUOTED: the line is the guest's.
		return fmt.Errorf("%w: expected %q", ErrNotHeld, want)
	}

	return nil
}

// refusalIn is the final refusal a line of the guest's says, wherever in an exchange it
// is read: "unfit" (ErrUnfit) or "not-unique" (ErrNotUnique), with its closed reason.
// Nil for any other line.
func refusalIn(line string) error {
	switch word, reason, _ := strings.Cut(line, " "); word {
	case Unfit:
		return refusalOf(ErrUnfit, reason)
	case NotUnique:
		return refusalOf(ErrNotUnique, reason)
	default:
		return nil
	}
}

// AwaitHeld reads a guest's "held" from stream: the guest is at its hold. A guest that
// answers a refusal is refused for good.
func AwaitHeld(stream io.Reader) error {
	first, err := ReadLine(bufio.NewReader(stream))
	if err != nil {
		return fmt.Errorf("guesthold: read %q: %w", Held, err)
	}

	if err := refusalIn(first); err != nil {
		return err
	}

	if first != Held {
		// NEVER QUOTED: the line is the guest's.
		return fmt.Errorf("%w: expected %q", ErrNotHeld, Held)
	}

	return nil
}

// AskClaim reads a golden build's guest's "held" from stream and asks which application it
// built (#518): its commit and its declaration's digest, or claimed false for none. A guest
// that ends the connection before a byte of its claim is ErrClaimUnanswered: a guest whose
// billet predates the claim answers so, and so does one whose connection was cut, so the
// caller asks again before it reads one as having built none. A guest that answers a
// refusal is refused for good, and anything else unreadable is an error, asked again.
func AskClaim(stream io.ReadWriter) (string, string, bool, error) {
	r := bufio.NewReader(stream)

	first, err := ReadLine(r)
	if err != nil {
		return "", "", false, fmt.Errorf("guesthold: read %q: %w", Held, err)
	}

	if err := refusalIn(first); err != nil {
		return "", "", false, err
	}

	if first != Held {
		// NEVER QUOTED: the line is the guest's.
		return "", "", false, fmt.Errorf("%w: expected %q", ErrNotHeld, Held)
	}

	if _, err := io.WriteString(stream, Claim+"\n"); err != nil {
		return "", "", false, fmt.Errorf("guesthold: write %q: %w", Claim, err)
	}

	answer, err := ReadLine(r)

	switch {
	case errors.Is(err, io.EOF):
		return "", "", false, ErrClaimUnanswered
	case err != nil:
		return "", "", false, fmt.Errorf("guesthold: read the claim: %w", err)
	case answer == Unclaimed:
		return "", "", false, nil
	}

	word, rest, _ := strings.Cut(answer, " ")
	commit, rest, _ := strings.Cut(rest, " ")
	digest, starts, said := strings.Cut(rest, " ")

	switch {
	case word != Claimed || !isCommit(commit) || !isFileDigest(digest) || (said && starts != Starts):
		// NEVER QUOTED: the line is the guest's.
		return "", "", false, fmt.Errorf("%w: the claim is not one", ErrNotHeld)
	case !said:
		// A GUEST THAT BUILDS BUT STARTS NOTHING, older than the workspace's start: every
		// workspace restored from it would run its warm services alone, so it built none.
		return "", "", false, nil
	}

	return commit, digest, true, nil
}

// isCommit is a whole commit's name as git writes one.
func isCommit(s string) bool { return len(s) == 40 && lowerHex(s) }

// isFileDigest is a declaration's digest: sha256 and 64 lowercase hexadecimal digits.
func isFileDigest(s string) bool {
	hex, ok := strings.CutPrefix(s, "sha256:")

	return ok && len(hex) == 64 && lowerHex(hex)
}

func lowerHex(s string) bool {
	for i := range len(s) {
		if (s[i] < '0' || s[i] > '9') && (s[i] < 'a' || s[i] > 'f') {
			return false
		}
	}

	return true
}

// ProveUnique asks a fork held at its hold to make itself unique against now, the
// node's time read just before it is written, judges the barrier it ran and its clock
// (judgeClock), and answers the identity it proved. A fork that says it cannot is
// refused for good (ErrNotUnique), and so are one whose barrier proves less than
// MinBarrierRevision, one whose clock is not this node's, and one already released
// (ErrReleasedUnproved), which no node did before reading a proof; anything else
// unreadable is asked again by the caller, since it proves nothing either way.
func ProveUnique(stream io.ReadWriter, now func() time.Time) (Identity, error) {
	id, _, err := ProveUniqueRevision(stream, now)

	return id, err
}

// ProveUniqueRevision is ProveUnique, answering also the revision of the barrier the
// fork ran, which says what else its billet does (ReceivesSecrets).
func ProveUniqueRevision(stream io.ReadWriter, now func() time.Time) (Identity, int, error) {
	r := bufio.NewReader(stream)

	first, err := ReadLine(r)
	if err != nil {
		return Identity{}, 0, fmt.Errorf("guesthold: read %q: %w", Held, err)
	}

	if err := refusalIn(first); err != nil {
		return Identity{}, 0, err
	}

	switch {
	case first == Released:
		return Identity{}, 0, ErrReleasedUnproved
	case first != Held:
		return Identity{}, 0, fmt.Errorf("%w: expected %q", ErrNotHeld, Held)
	}

	if _, err := io.WriteString(stream, Unique+" "+strconv.FormatInt(now().UnixNano(), 10)+"\n"); err != nil {
		return Identity{}, 0, fmt.Errorf("guesthold: write %q: %w", Unique, err)
	}

	answer, err := ReadLine(r)
	if err != nil {
		return Identity{}, 0, fmt.Errorf("guesthold: read the fork's proof: %w", err)
	}

	if err := refusalIn(answer); err != nil {
		return Identity{}, 0, err
	}

	word, rest, _ := strings.Cut(answer, " ")

	switch {
	case answer == Released:
		return Identity{}, 0, ErrReleasedUnproved
	case word == Unique:
		// A BARRIER THAT PROVES LESS THAN THIS NODE REQUIRES is not one, whatever else the
		// proof says: the golden runs the barrier of the billet that captured it, which
		// nothing else can tell. A proof that names none is an older barrier's; one whose
		// revision cannot be read is not a proof, and is asked again.
		digests, revision, named := strings.Cut(rest, " barrier ")
		if !named {
			return Identity{}, 0, refusalOf(ErrNotUnique, RefusedUnsupported)
		}

		n, err := strconv.Atoi(revision)
		if err != nil {
			return Identity{}, 0, fmt.Errorf("%w: a barrier's revision that is not a number", ErrNotHeld)
		}

		if n < MinBarrierRevision {
			return Identity{}, 0, refusalOf(ErrNotUnique, RefusedUnsupported)
		}

		id, err := ParseIdentity(digests)
		if err != nil {
			return Identity{}, 0, fmt.Errorf("%w: %w", ErrNotHeld, err)
		}

		if err := judgeClock(r, stream, now); err != nil {
			return Identity{}, 0, err
		}

		return id, n, nil
	default:
		// NEVER QUOTED: the line is the guest's.
		return Identity{}, 0, fmt.Errorf("%w: expected %q or %q", ErrNotHeld, Unique, NotUnique)
	}
}

// ReleaseHeld releases a fork from its hold: a fork already released answers
// "released" at once; one still held answers "held", is written "release" and answers
// "released". Anything else is not a fork at its hold.
func ReleaseHeld(stream io.ReadWriter) error {
	return ReleaseHeldIf(stream, nil, nil)
}

// ReleaseHeldIf is ReleaseHeld that asks proceed, once the fork has said it is held and
// before "release" is written, whether to write it: an error from proceed is answered,
// and nothing is written. It calls wrote once the whole line is written, the first
// moment the guest could have it. Either may be nil.
func ReleaseHeldIf(stream io.ReadWriter, proceed func() error, wrote func()) error {
	r := bufio.NewReader(stream)

	first, err := ReadLine(r)
	if err != nil {
		return fmt.Errorf("guesthold: read %q: %w", Held, err)
	}

	if first == Released {
		return nil
	}

	if err := refusalIn(first); err != nil {
		return err
	}

	if first != Held {
		// NEVER QUOTED: the line is the guest's.
		return fmt.Errorf("%w: expected %q or %q", ErrNotHeld, Held, Released)
	}

	if proceed != nil {
		if err := proceed(); err != nil {
			return err
		}
	}

	// A LINE WRITTEN WHOLE is one the guest could have; a part of one, or none, is not.
	n, err := io.WriteString(stream, Release+"\n")
	if n == len(Release)+1 && wrote != nil {
		wrote()
	}

	if err != nil {
		return fmt.Errorf("guesthold: write %q: %w", Release, err)
	}

	answer, err := ReadLine(r)
	if err != nil {
		return fmt.Errorf("guesthold: read %q: %w", Released, err)
	}

	if err := refusalIn(answer); err != nil {
		return err
	}

	if answer != Released {
		// NEVER QUOTED: the line is the guest's.
		return fmt.Errorf("%w: expected %q", ErrNotHeld, Released)
	}

	return nil
}

// AnswerReleased is a released guest's half of one connection: "released", and nothing
// it is told changes that.
func AnswerReleased(stream io.Writer) error {
	if _, err := io.WriteString(stream, Released+"\n"); err != nil {
		return fmt.Errorf("guesthold: write %q: %w", Released, err)
	}

	return nil
}

// judgeClock asks a fork that proved itself for its clock and refuses one more than
// ClockTolerance from this node's: the question and the answer are timed here, after
// the barrier, so the fork's time is known to lie between them, and an exchange that
// took longer than the tolerance tells nothing and is asked again.
//
// BRACKETED, NOT SAMPLED ONCE: a proof's clock read as it was written and judged as it
// arrived passes a fork as fast as the proof was slow to arrive.
func judgeClock(r *bufio.Reader, stream io.Writer, now func() time.Time) error {
	asked := now()

	if _, err := io.WriteString(stream, Clock+"\n"); err != nil {
		return fmt.Errorf("guesthold: write %q: %w", Clock, err)
	}

	answer, err := ReadLine(r)
	if err != nil {
		return fmt.Errorf("guesthold: read the fork's clock: %w", err)
	}

	answered := now()

	if err := refusalIn(answer); err != nil {
		return err
	}

	if answer == Released {
		return ErrReleasedUnproved
	}

	word, rest, _ := strings.Cut(answer, " ")
	if word != Clock {
		// NEVER QUOTED: the line is the guest's.
		return fmt.Errorf("%w: expected %q", ErrNotHeld, Clock)
	}

	guest, ok := nodeTime(rest)
	if !ok {
		return fmt.Errorf("%w: a clock that is not a time", ErrNotHeld)
	}

	if answered.Sub(asked) > ClockTolerance {
		return fmt.Errorf("%w: the fork took %s to say its clock", ErrNotHeld, answered.Sub(asked))
	}

	// A NODE CLOCK THAT STEPPED while it was asked brackets nothing: its wall clock moved
	// apart from the time that passed, and the bracket is of wall times.
	if drift := answered.Round(0).Sub(asked.Round(0)) - answered.Sub(asked); drift > clockStep || drift < -clockStep {
		return fmt.Errorf("%w: this node's clock stepped while the fork said its own", ErrNotHeld)
	}

	if guest.Before(asked.Add(-ClockTolerance)) || guest.After(answered.Add(ClockTolerance)) {
		return refusalOf(ErrNotUnique, RefusedClock)
	}

	return nil
}

// nodeTime reads a time as a line carries it, in nanoseconds since the epoch: the
// node's in its question, the fork's in its answer about its clock.
func nodeTime(s string) (time.Time, bool) {
	ns, err := strconv.ParseInt(s, 10, 64)
	if err != nil || ns <= 0 {
		return time.Time{}, false
	}

	return time.Unix(0, ns), true
}

// Fork is what a guest at its hold knows of being made unique: whether it could be a
// golden at all, and the barrier that makes a fork of it unique, run the first time a
// node asks and answered the same every time after.
type Fork struct {
	// Unfit, asked on every connection until the fork has proved itself, says why this
	// guest cannot be a golden, one of the closed set, or nothing: an unfit guest
	// answers "unfit" rather than "held", and is never captured or released. Asked each
	// time, so what runs when a node asks is what is judged. Nil is a guest with nothing
	// to judge.
	Unfit func() string
	// Prove makes the fork unique against the node's time, received at the instant
	// given, and answers its identity, or why it could not.
	Prove func(host time.Time, received time.Time) (Identity, string)
	// Stopping reports whether the guest's hold is ending: a release then is refused, so
	// nothing starts in a guest that is stopping. Nil never stops.
	Stopping func() bool
	// Claim answers the application a golden build's guest built (#518): its commit and
	// its declaration's digest, or two empties for none. Nil claims none.
	Claim func() (commit, digest string)

	mu      sync.Mutex
	asked   bool
	passed  bool
	id      Identity
	refusal string
}

// prove runs the barrier the first time it is asked, and answers what that run ended in
// every time after.
//
// THE FIRST OUTCOME IS KEPT, A REFUSAL'S TOO: a barrier that refused may have changed
// the guest before it did (removed the golden's host keys, stopped a service), and run
// again it would start from what it changed, not from the golden, and could pass on it.
// A node whose answer was lost asks again and hears the same refusal. Only a restored
// fork is asked (a capture asks only whether the guest is held), so nothing a golden
// keeps reaches its forks.
func (f *Fork) prove(host, received time.Time) (Identity, string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if !f.asked {
		f.asked = true

		id, refusal := f.Prove(host, received)
		f.passed, f.id, f.refusal = refusal == "", id, refusal
	}

	return f.id, f.refusal
}

// proven reports whether the barrier ran and passed.
func (f *Fork) proven() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.passed
}

// Answer is the guest's half of one connection: it writes "held" (or "unfit"), then
// reads one line. "unique" and a time runs the barrier and answers its proof, and then
// its clock when asked, and the guest stays held; "release" releases it, after writing
// "released", only once it has proved itself unique. Anything else, or a connection
// cut, leaves the guest held.
func Answer(stream io.ReadWriter, fork *Fork) (bool, error) {
	// FIT IS A GOLDEN'S QUESTION: a fork that proved itself is judged by its proof, and
	// what starts in it after is the fork's own.
	if fork.Unfit != nil && !fork.proven() {
		if why := fork.Unfit(); why != "" {
			if _, err := io.WriteString(stream, Unfit+" "+why+"\n"); err != nil {
				return false, fmt.Errorf("guesthold: write %q: %w", Unfit, err)
			}

			return false, nil
		}
	}

	if _, err := io.WriteString(stream, Held+"\n"); err != nil {
		return false, fmt.Errorf("guesthold: write %q: %w", Held, err)
	}

	r := bufio.NewReader(stream)

	got, err := ReadLine(r)
	if err != nil {
		return false, err
	}

	received := time.Now()

	word, rest, _ := strings.Cut(got, " ")

	switch {
	case word == Unique:
		// A TIME THAT IS NOT ONE proves nothing and is not answered: the guest stays held.
		host, ok := nodeTime(rest)
		if !ok {
			return false, nil
		}

		// THE BARRIER'S BOUND, not a line's: a stream that can be given a deadline is.
		if d, ok := stream.(interface{ SetDeadline(t time.Time) error }); ok {
			if err := d.SetDeadline(time.Now().Add(ProveBound)); err != nil {
				return false, fmt.Errorf("guesthold: bound the proof: %w", err)
			}
		}

		id, refusal := fork.prove(host, received)

		answer := Unique + " " + id.String() + " barrier " + strconv.Itoa(BarrierRevision)
		if refusal != "" {
			answer = NotUnique + " " + refusal
		}

		if _, err := io.WriteString(stream, answer+"\n"); err != nil {
			return false, fmt.Errorf("guesthold: write the proof: %w", err)
		}

		if refusal != "" {
			return false, nil
		}

		// THE CLOCK AS IT IS ASKED FOR, read the moment the question arrives, so the node
		// knows it lies between its asking and this answer.
		asked, err := ReadLine(r)
		if err != nil || asked != Clock {
			return false, err
		}

		if _, err := io.WriteString(stream, Clock+" "+strconv.FormatInt(time.Now().UnixNano(), 10)+"\n"); err != nil {
			return false, fmt.Errorf("guesthold: write %q: %w", Clock, err)
		}

		return false, nil
	case got == Claim:
		// THE BUILD'S CLAIM, which only a golden build's guest makes, and only before it is
		// proved: a fork's application is its golden's, judged at the golden's capture.
		answer := Unclaimed

		if fork.Claim != nil && !fork.proven() {
			if commit, digest := fork.Claim(); isCommit(commit) && isFileDigest(digest) {
				answer = Claimed + " " + commit + " " + digest + " " + Starts
			}
		}

		if _, err := io.WriteString(stream, answer+"\n"); err != nil {
			return false, fmt.Errorf("guesthold: write %q: %w", answer, err)
		}

		return false, nil
	case got == Release && fork.proven() && (fork.Stopping == nil || !fork.Stopping()):
		if _, err := io.WriteString(stream, Released+"\n"); err != nil {
			return false, fmt.Errorf("guesthold: write %q: %w", Released, err)
		}

		return true, nil
	default:
		// A RELEASE BEFORE A PROOF, or any other word: still held.
		return false, nil
	}
}
