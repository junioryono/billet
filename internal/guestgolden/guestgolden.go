// Package guestgolden is an application's golden build in its guest (#518): `billet guest
// golden build`, which the agent runs before its hold when its metadata names an
// application. It takes the build's repository token at a receiver of its own, clones the
// commit its declaration was admitted at, and stops the receiver and drops the token
// before it reads anything of the repository's; and it records what became of the build
// for the hold, which answers from that record alone: the commit the clone holds and the
// digest of the declaration's bytes as that commit stores them, never what the metadata
// said. What it records is its guest's word.
package guestgolden

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/guesthold"
)

// OutcomePath is where a build's guest records what became of its build: root's alone,
// read by its hold.
const OutcomePath = "/var/lib/billet/golden-build.json"

// TokenWait is the longest a build waits for its token, and a build waits no longer than
// its own build.timeout either (nnjhfi-b0, 2026-12-03): the control plane carries the token
// on its polls of the build's hold, and a node's command lapses ten minutes after it is
// queued, so ten minutes is several polls and one lost to that lapse.
const TokenWait = 10 * time.Minute

// tokenPoll is how often the build looks for its token while it waits.
const tokenPoll = 250 * time.Millisecond

// maxOutcome bounds an outcome's record, as written and as read.
const maxOutcome = 1024

// State is what became of a build.
type State string

const (
	// Built is a build whose stack its guest brought up and holds as the declaration says.
	Built State = "built"
	// Failed is a build that ended without one, for a reason of guesthold's closed set.
	Failed State = "failed"
)

// failedReasons are the reasons a build fails for: the unfit reasons guesthold answers
// that are a build's own.
var failedReasons = map[string]bool{
	guesthold.RefusedBuild: true, guesthold.RefusedUnclassified: true, guesthold.RefusedUnhealthy: true,
	guesthold.RefusedTimedOut: true, guesthold.RefusedToken: true, guesthold.RefusedWarm: true,
}

// FailedReasons is every reason a build may fail for, for a test that holds them to the
// hold's and the wire's.
func FailedReasons() []string {
	out := make([]string, 0, len(failedReasons))
	for r := range failedReasons {
		out = append(out, r)
	}

	return out
}

// Outcome is what became of a build, as its guest records it.
type Outcome struct {
	State State `json:"state"`
	// Reason is a failed build's, one of FailedReasons.
	Reason string `json:"reason,omitempty"`
	// Commit and Digest are what the build read, once it read them: the commit its clone
	// holds and the digest of its declaration as that commit stores it.
	Commit string `json:"commit,omitempty"`
	Digest string `json:"digest,omitempty"`
}

var (
	commitGrammar = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestGrammar = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Check refuses an outcome no build records: a state of the set, a reason only a failed
// build's and of its set, and a built one naming the commit and digest it read.
func (o Outcome) Check() error {
	claimed := o.Commit != "" || o.Digest != ""
	if claimed && (!commitGrammar.MatchString(o.Commit) || !digestGrammar.MatchString(o.Digest)) {
		return errors.New("guestgolden: an outcome names no whole commit and digest")
	}

	switch o.State {
	case Built:
		if o.Reason != "" || !claimed {
			return errors.New("guestgolden: a built outcome names a reason, or not what it built")
		}
	case Failed:
		if !failedReasons[o.Reason] {
			return errors.New("guestgolden: a failed outcome names no reason of the set")
		}
	default:
		return errors.New("guestgolden: an outcome of no state of the set")
	}

	return nil
}

// Request is what an application's build is told by its metadata: the repository by
// name, the commit its declaration was admitted at, the digest of that declaration as
// admitted, and its build.timeout.
type Request struct {
	Repository string
	Commit     string
	Digest     string
	Timeout    time.Duration
}

// Check refuses a request the build cannot be run from.
func (r Request) Check() error {
	switch {
	case !strings.Contains(r.Repository, "/") || len(r.Repository) > 201:
		return errors.New("guestgolden: the build names no repository")
	case !commitGrammar.MatchString(r.Commit):
		return errors.New("guestgolden: the build names no whole commit")
	case !digestGrammar.MatchString(r.Digest):
		return errors.New("guestgolden: the build names no declaration's digest")
	case r.Timeout <= 0 || r.Timeout > goldenspec.MaxBuildTimeout:
		return errors.New("guestgolden: the build's timeout is not one a declaration may name")
	}

	return nil
}

// Steps is what a build does in its guest, each a function so a test runs the build
// without a guest.
type Steps struct {
	// Receive starts the receiver the build's token is pushed to, taking a token and
	// nothing else; its stop ends it, its listener closed, once no exchange is under way.
	Receive func(ctx context.Context) (stop func() error, err error)
	// TokenHeld reports whether the receiver holds the token: an error is could-not-tell.
	TokenHeld func() (bool, error)
	// Clone clones req into checkout through the guest's credential helper, fetching the
	// commit and writing nothing to the work tree (guestclone.Options.NoCheckout).
	Clone func(ctx context.Context, req guestclone.Request, checkout string) guestclone.Outcome
	// ReadFile answers a file as the checkout's commit stores it (guestclone.ReadFile).
	ReadFile func(ctx context.Context, checkout, commit, name string) ([]byte, error)
	// Drop overwrites and removes what the receiver held, and unmounts its ramfs.
	Drop func() error
	// Now is the clock the token's wait is measured on; nil is time.Now.
	Now func() time.Time
	// Poll is how often the wait looks for the token; zero is tokenPoll.
	Poll time.Duration
	// Stack brings the declared stack up once the token is gone; a build given none is unfit.
	Stack StackSteps
}

func (s Steps) now() time.Time {
	if s.Now == nil {
		return time.Now()
	}

	return s.Now()
}

// Build runs an application's build in its guest and answers what became of it. It never
// returns without having stopped the receiver it started and dropped what that held, or
// answered failed for its token where either could not be done.
//
// NOTHING OF THE REPOSITORY'S IS READ WHILE ITS TOKEN MAY BE HELD: the clone fetches the
// commit through git's credential helper and points HEAD at it without writing the work
// tree (Steps.Clone is asked for no checkout), so git applies none of its attributes; only
// once the receiver is stopped and the token dropped is the declaration read, from the
// commit's objects. The token reads that one repository, and is proved dead before any
// capture.
func Build(ctx context.Context, req Request, checkout string, steps Steps) Outcome {
	if err := req.Check(); err != nil {
		return Outcome{State: Failed, Reason: guesthold.RefusedBuild}
	}

	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()

	// A RECEIVER THAT DID NOT START touched nothing, and drops nothing: its port may be
	// another's, whose store is not this build's to empty.
	stop, err := steps.Receive(ctx)
	if err != nil {
		return Outcome{State: Failed, Reason: guesthold.RefusedToken}
	}

	// STOPPED, THEN DROPPED, ON EVERY PATH FROM HERE: a push that lands between the last look
	// and the stop is dropped with the rest.
	release := func() error { return errors.Join(stop(), steps.Drop()) }

	if !awaitToken(ctx, req, steps) {
		_ = release() //nolint:errcheck // the build fails for its token either way

		return Outcome{State: Failed, Reason: guesthold.RefusedToken}
	}

	cloned := steps.Clone(ctx, guestclone.Request{Repository: req.Repository, Ref: req.Commit}, checkout)

	if err := release(); err != nil {
		return Outcome{State: Failed, Reason: guesthold.RefusedToken}
	}

	if ctx.Err() != nil {
		return Outcome{State: Failed, Reason: guesthold.RefusedTimedOut}
	}

	// THE COMMIT THE CLONE HOLDS, never the one the metadata named: a clone at another is no
	// build of the declaration admitted.
	if cloned.State != guestclone.Cloned || !strings.EqualFold(cloned.Commit, req.Commit) {
		return Outcome{State: Failed, Reason: guesthold.RefusedBuild}
	}

	commit := strings.ToLower(cloned.Commit)

	raw, err := steps.ReadFile(ctx, checkout, commit, goldenspec.Path)

	switch {
	case ctx.Err() != nil:
		return Outcome{State: Failed, Reason: guesthold.RefusedTimedOut}
	case err != nil:
		return Outcome{State: Failed, Reason: guesthold.RefusedBuild}
	}

	// THE DIGEST OF THE BYTES READ, compared, never echoed: what the hold claims is what this
	// guest holds.
	digest := goldenspec.FileDigest(raw)
	if digest != req.Digest {
		return Outcome{State: Failed, Reason: guesthold.RefusedBuild, Commit: commit, Digest: digest}
	}

	spec, err := goldenspec.Parse(raw)
	if err != nil {
		return Outcome{State: Failed, Reason: guesthold.RefusedBuild, Commit: commit, Digest: digest}
	}

	if why := bringUp(ctx, spec, checkout, commit, steps.Stack); why != "" {
		return Outcome{State: Failed, Reason: why, Commit: commit, Digest: digest}
	}

	if ctx.Err() != nil {
		return Outcome{State: Failed, Reason: guesthold.RefusedTimedOut, Commit: commit, Digest: digest}
	}

	// BUILT, what this guest read and brought up: the hold claims it. A fork's barrier does
	// not yet know the warm stack's units (docker.service, each container's scope), so it
	// answers such a guest unfit until it carries a warm stack across a fork (#518's next
	// part), and no golden of it is captured before then.
	return Outcome{State: Built, Commit: commit, Digest: digest}
}

// awaitToken waits for the receiver to hold the build's token, within TokenWait and the
// build's own timeout, and reports whether it does. A look that could not tell looks
// again; only a token held ends the wait early.
func awaitToken(ctx context.Context, req Request, steps Steps) bool {
	deadline := steps.now().Add(min(TokenWait, req.Timeout))

	for {
		// THE DEADLINE FIRST: a guest paused across it that finds a token on waking took it
		// past its bound.
		if !steps.now().Before(deadline) {
			return false
		}

		// AND AGAIN ONCE ONE IS SEEN: a guest paused during the look took it past its bound.
		if held, err := steps.TokenHeld(); err == nil && held {
			return steps.now().Before(deadline) && ctx.Err() == nil
		}

		pause := time.NewTimer(cmp.Or(steps.Poll, tokenPoll))

		select {
		case <-ctx.Done():
			pause.Stop()

			return false
		case <-pause.C:
		}
	}
}

// WriteOutcome records o at path, root's alone, whole or not at all (durablefile's one
// ordering).
func WriteOutcome(path string, o Outcome) error {
	if err := o.Check(); err != nil {
		return err
	}

	raw, err := json.Marshal(o)
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := (durablefile.Installer{}).MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("guestgolden: make the outcome's directory: %w", err)
	}

	_, err = durablefile.Installer{}.Install(dir, filepath.Base(path), 0o600, func(w io.Writer) error {
		_, err := w.Write(raw)

		return err
	})
	if err != nil {
		return fmt.Errorf("guestgolden: record the outcome: %w", err)
	}

	return nil
}

// ErrNoOutcome is a build that recorded nothing: a build not yet run, or one that died
// before it could record.
var ErrNoOutcome = errors.New("guestgolden: the build recorded no outcome")

// ReadOutcome reads the outcome recorded at path, strictly and bounded: ErrNoOutcome only
// for a path that does not exist, and anything unread an error, never an outcome.
func ReadOutcome(path string) (Outcome, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return Outcome{}, ErrNoOutcome
	}

	if err != nil {
		return Outcome{}, fmt.Errorf("guestgolden: read the outcome: %w", err)
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxOutcome+1))
	if err != nil {
		return Outcome{}, fmt.Errorf("guestgolden: read the outcome: %w", err)
	}

	if len(raw) > maxOutcome {
		return Outcome{}, errors.New("guestgolden: the outcome is past its bound")
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var o Outcome
	if err := dec.Decode(&o); err != nil {
		return Outcome{}, errors.New("guestgolden: the outcome is not one record")
	}

	// ONE JSON VALUE AND NOTHING AFTER IT: More answers false on a stray closing bracket.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Outcome{}, errors.New("guestgolden: the outcome is not one record")
	}

	if err := o.Check(); err != nil {
		return Outcome{}, err
	}

	return o, nil
}
