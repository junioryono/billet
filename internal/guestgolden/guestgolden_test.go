package guestgolden

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/guesthold"
)

const (
	aCommit       = "0123456789abcdef0123456789abcdef01234567"
	otherCommit   = "89abcdef0123456789abcdef0123456789abcdef"
	declaration   = "version: 1\ncompose: {files: [compose.yaml], project: app}\nservices:\n  db: {class: warm, health: compose}\n"
	theCheckout   = "/work/acme/web"
	theRepository = "acme/web"
)

var aDigest = goldenspec.FileDigest([]byte(declaration))

func aRequest() Request {
	return Request{Repository: theRepository, Commit: aCommit, Digest: aDigest, Timeout: 20 * time.Minute}
}

// guest is a build's guest as its steps see it: what each step was asked, in order, and
// what each answers.
type guest struct {
	mu     sync.Mutex
	events []string

	receiveErr error
	stopErr    error
	dropErr    error
	// tokenAt is the clock's reading from which the token is held; zero is never.
	tokenAt time.Duration
	cloned  guestclone.Outcome
	file    []byte
	fileErr error

	clock time.Duration
	step  time.Duration
}

func (g *guest) record(e string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.events = append(g.events, e)
}

func (g *guest) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.events)
}

var epoch = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func (g *guest) steps() Steps {
	return Steps{
		Receive: func(context.Context) (func() error, error) {
			g.record("receive")

			if g.receiveErr != nil {
				return nil, g.receiveErr
			}

			return func() error { g.record("stop"); return g.stopErr }, nil
		},
		TokenHeld: func() (bool, error) {
			g.mu.Lock()
			defer g.mu.Unlock()

			held := g.tokenAt != 0 && g.clock >= g.tokenAt
			g.clock += g.step

			return held, nil
		},
		Clone: func(_ context.Context, req guestclone.Request, checkout string) guestclone.Outcome {
			g.record("clone " + req.Repository + "@" + req.Ref + " into " + checkout)

			return g.cloned
		},
		ReadFile: func(_ context.Context, checkout, commit, name string) ([]byte, error) {
			g.record("read " + name + "@" + commit + " in " + checkout)

			return g.file, g.fileErr
		},
		Drop: func() error { g.record("drop"); return g.dropErr },
		Now: func() time.Time {
			g.mu.Lock()
			defer g.mu.Unlock()

			return epoch.Add(g.clock)
		},
		Poll: time.Millisecond,
	}
}

func aGuest() *guest {
	return &guest{tokenAt: time.Second, step: time.Second,
		cloned: guestclone.Outcome{State: guestclone.Cloned, Commit: aCommit}, file: []byte(declaration)}
}

// A BUILD READS NOTHING OF ITS REPOSITORY WHILE ITS TOKEN MAY BE HELD (#518): the receiver
// is started, the token waited for, the commit cloned, and the receiver stopped and its
// store dropped, in that order, before the declaration is read from the commit the clone
// holds. This release brings no stack up, so even a build whose declaration is what was
// admitted is unfit, naming what it read.
func TestABuildReadsNothingOfItsRepositoryWhileItsTokenMayBeHeld(t *testing.T) {
	t.Parallel()

	g := aGuest()

	got := Build(t.Context(), aRequest(), theCheckout, g.steps())

	want := Outcome{State: Failed, Reason: guesthold.RefusedBuild, Commit: aCommit, Digest: aDigest}
	if got != want {
		t.Errorf("Build = %+v, want %+v", got, want)
	}

	wantEvents := []string{"receive", "clone acme/web@" + aCommit + " into " + theCheckout, "stop", "drop",
		"read " + goldenspec.Path + "@" + aCommit + " in " + theCheckout}
	if events := g.seen(); !slices.Equal(events, wantEvents) {
		t.Errorf("the build's steps were %q, want %q", events, wantEvents)
	}
}

// WHAT A BUILD RECORDS IS WHAT ITS GUEST READ, NEVER WHAT ITS METADATA SAID (#518): a clone
// at another commit than the one asked is no build of it, and a declaration whose bytes are
// not the ones admitted is recorded by the digest of the bytes read.
func TestWhatABuildRecordsIsWhatItsGuestRead(t *testing.T) {
	t.Parallel()

	moved := aGuest()
	moved.cloned.Commit = otherCommit

	if got := Build(t.Context(), aRequest(), theCheckout, moved.steps()); got !=
		(Outcome{State: Failed, Reason: guesthold.RefusedBuild}) {
		t.Errorf("a clone at another commit: Build = %+v, want unfit for its build, claiming nothing", got)
	}

	if slices.ContainsFunc(moved.seen(), func(e string) bool { return strings.HasPrefix(e, "read ") }) {
		t.Errorf("a clone at another commit was read: %q", moved.seen())
	}

	changed := aGuest()
	changed.file = []byte(declaration + "# another\n")

	got := Build(t.Context(), aRequest(), theCheckout, changed.steps())
	if got.Reason != guesthold.RefusedBuild || got.Digest != goldenspec.FileDigest(changed.file) ||
		got.Digest == aDigest {
		t.Errorf("a declaration not the one admitted: Build = %+v, want the digest of the bytes read", got)
	}

	refused := aGuest()
	refused.file = []byte("version: 1\nnot: a declaration\n")

	req := aRequest()
	req.Digest = goldenspec.FileDigest(refused.file)

	if got := Build(t.Context(), req, theCheckout, refused.steps()); got.State != Failed ||
		got.Reason != guesthold.RefusedBuild {
		t.Errorf("a declaration the rules refuse: Build = %+v, want unfit for its build", got)
	}

	unread := aGuest()
	unread.fileErr = guestclone.ErrNoFile

	if got := Build(t.Context(), aRequest(), theCheckout, unread.steps()); got !=
		(Outcome{State: Failed, Reason: guesthold.RefusedBuild}) {
		t.Errorf("a declaration the commit does not hold: Build = %+v, want unfit for its build", got)
	}
}

// A TOKEN IS WAITED FOR NO LONGER THAN TEN MINUTES, NOR THE BUILD'S OWN TIMEOUT (nnjhfi-b0,
// 2026-12-03), and a build whose token never came, or whose receiver could not be stopped
// or its store dropped, is unfit for its token, its store dropped, and nothing cloned or
// read after.
func TestABuildsTokenIsWaitedForWithinItsBound(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		timeout, tokenAt time.Duration
		held             bool
	}{
		"within ten minutes":       {20 * time.Minute, 9 * time.Minute, true},
		"past ten minutes":         {20 * time.Minute, 11 * time.Minute, false},
		"within a shorter timeout": {2 * time.Minute, 60 * time.Second, true},
		"past a shorter timeout":   {2 * time.Minute, 3 * time.Minute, false},
		"never":                    {20 * time.Minute, 0, false},
	} {
		g := aGuest()
		g.tokenAt, g.step = c.tokenAt, 30*time.Second

		req := aRequest()
		req.Timeout = c.timeout

		got := Build(t.Context(), req, theCheckout, g.steps())
		cloned := slices.ContainsFunc(g.seen(), func(e string) bool { return strings.HasPrefix(e, "clone ") })

		switch {
		case c.held && (!cloned || got.Commit != aCommit):
			t.Errorf("%s: Build = %+v after %q, want the token taken and the commit cloned", name, got, g.seen())
		case !c.held && (cloned || got != (Outcome{State: Failed, Reason: guesthold.RefusedToken})):
			t.Errorf("%s: Build = %+v after %q, want unfit for its token, nothing cloned", name, got, g.seen())
		}

		if events := g.seen(); !slices.Contains(events, "stop") || !slices.Contains(events, "drop") {
			t.Errorf("%s: the build's steps were %q, want its receiver stopped and its store dropped", name, events)
		}
	}

	for name, g := range map[string]*guest{
		"a receiver that did not stop": {stopErr: errors.New("stop")},
		"a store that was not dropped": {dropErr: errors.New("drop")},
	} {
		base := aGuest()
		base.stopErr, base.dropErr = g.stopErr, g.dropErr

		if got := Build(t.Context(), aRequest(), theCheckout, base.steps()); got !=
			(Outcome{State: Failed, Reason: guesthold.RefusedToken}) {
			t.Errorf("%s: Build = %+v, want unfit for its token", name, got)
		}

		events := base.seen()
		if !slices.Contains(events, "drop") ||
			slices.ContainsFunc(events, func(e string) bool { return strings.HasPrefix(e, "read ") }) {
			t.Errorf("%s: the build's steps were %q, want its store dropped and nothing read", name, events)
		}
	}

	// A RECEIVER THAT DID NOT START DROPS NOTHING: its port may be another's, whose store is not
	// this build's to empty.
	unstarted := aGuest()
	unstarted.receiveErr = errors.New("bind")

	if got := Build(t.Context(), aRequest(), theCheckout, unstarted.steps()); got !=
		(Outcome{State: Failed, Reason: guesthold.RefusedToken}) || !slices.Equal(unstarted.seen(), []string{"receive"}) {
		t.Errorf("a receiver that did not start: Build = %+v after %q, want unfit for its token, nothing else done",
			got, unstarted.seen())
	}
}

// A TOKEN FOUND PAST THE DEADLINE IS NOT TAKEN: a guest paused across its bound that finds a
// token on waking took it past its bound.
func TestATokenFoundPastItsDeadlineIsNotTaken(t *testing.T) {
	t.Parallel()

	g := aGuest()
	g.tokenAt, g.step = time.Nanosecond, 11*time.Minute

	steps := g.steps()
	looks := 0
	held := steps.TokenHeld
	steps.TokenHeld = func() (bool, error) {
		looks++
		if looks == 1 {
			// THE FIRST LOOK FINDS NOTHING, AND THE GUEST SLEEPS PAST ITS BOUND.
			if _, err := held(); err != nil {
				t.Errorf("the fake's look: %v", err)
			}

			return false, nil
		}

		return held()
	}

	if got := Build(t.Context(), aRequest(), theCheckout, steps); got !=
		(Outcome{State: Failed, Reason: guesthold.RefusedToken}) {
		t.Errorf("a token found past the deadline: Build = %+v after %q, want unfit for its token", got, g.seen())
	}
}

// A REQUEST NO DECLARATION COULD MAKE STARTS NOTHING.
func TestABuildRequestIsHeldToItsRules(t *testing.T) {
	t.Parallel()

	for name, mutate := range map[string]func(*Request){
		"no repository":           func(r *Request) { r.Repository = "" },
		"a branch":                func(r *Request) { r.Commit = "main" },
		"no digest":               func(r *Request) { r.Digest = "" },
		"no timeout":              func(r *Request) { r.Timeout = 0 },
		"a timeout past the most": func(r *Request) { r.Timeout = goldenspec.MaxBuildTimeout + time.Second },
	} {
		g := aGuest()
		req := aRequest()
		mutate(&req)

		if got := Build(t.Context(), req, theCheckout, g.steps()); got !=
			(Outcome{State: Failed, Reason: guesthold.RefusedBuild}) || len(g.seen()) != 0 {
			t.Errorf("%s: Build = %+v after %q, want unfit for its build, nothing started", name, got, g.seen())
		}
	}
}

// AN OUTCOME IS RECORDED WHOLE AND READ STRICTLY: only a path that does not exist is no
// outcome, and a record of no outcome a build writes is an error, never an answer.
func TestAnOutcomeIsRecordedWholeAndReadStrictly(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "lib", "golden-build.json")

	if _, err := ReadOutcome(path); !errors.Is(err, ErrNoOutcome) {
		t.Fatalf("no record: ReadOutcome = %v, want ErrNoOutcome", err)
	}

	for _, o := range []Outcome{
		{State: Built, Commit: aCommit, Digest: aDigest},
		{State: Failed, Reason: guesthold.RefusedToken},
		{State: Failed, Reason: guesthold.RefusedBuild, Commit: aCommit, Digest: aDigest},
	} {
		if err := WriteOutcome(path, o); err != nil {
			t.Fatalf("WriteOutcome(%+v): %v", o, err)
		}

		if got, err := ReadOutcome(path); err != nil || got != o {
			t.Errorf("ReadOutcome = %+v, %v, want %+v", got, err, o)
		}
	}

	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the record's mode: %v, %v, want 0600", info, err)
	}

	for name, o := range map[string]Outcome{
		"built claiming nothing":   {State: Built},
		"built with a reason":      {State: Built, Reason: guesthold.RefusedBuild, Commit: aCommit, Digest: aDigest},
		"failed for no reason":     {State: Failed},
		"failed for the barrier's": {State: Failed, Reason: guesthold.RefusedIdentity},
		"half a claim":             {State: Failed, Reason: guesthold.RefusedBuild, Commit: aCommit},
		"no state":                 {Reason: guesthold.RefusedBuild},
	} {
		if err := WriteOutcome(path, o); err == nil {
			t.Errorf("%s: WriteOutcome wrote it", name)
		}
	}

	for name, raw := range map[string]string{
		"two records":              `{"state":"failed","reason":"token"}{"state":"failed","reason":"token"}`,
		"a field unknown":          `{"state":"failed","reason":"token","more":1}`,
		"a stray bracket after it": `{"state":"built","commit":"` + aCommit + `","digest":"` + aDigest + `"}}`,
		"not json":                 `failed`,
		"past its bound":           `{"state":"failed","reason":"token"}` + strings.Repeat(" ", maxOutcome),
	} {
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}

		if got, err := ReadOutcome(path); err == nil || errors.Is(err, ErrNoOutcome) {
			t.Errorf("%s: ReadOutcome = %+v, %v, want it unread", name, got, err)
		}
	}
}

// A TOKEN SEEN BY A LOOK THE GUEST WAS PAUSED DURING IS NOT TAKEN: the deadline is read again
// once one is seen.
func TestATokenSeenPastItsDeadlineIsNotTaken(t *testing.T) {
	t.Parallel()

	g := aGuest()
	g.tokenAt, g.step, g.clock = time.Nanosecond, 0, time.Nanosecond

	steps := g.steps()
	held := steps.TokenHeld
	steps.TokenHeld = func() (bool, error) {
		ok, err := held()

		// THE LOOK ITSELF SPANS THE BOUND.
		g.mu.Lock()
		g.clock += 11 * time.Minute
		g.mu.Unlock()

		return ok, err
	}

	if got := Build(t.Context(), aRequest(), theCheckout, steps); got !=
		(Outcome{State: Failed, Reason: guesthold.RefusedToken}) {
		t.Errorf("a token seen by a look past the deadline: Build = %+v after %q, want unfit for its token", got,
			g.seen())
	}
}

// A BUILD WHOSE BOUND ENDS WHILE ITS DECLARATION IS READ IS UNFIT FOR ITS TIMEOUT, never for
// its build: what the operator is told is why it ended.
func TestABuildThatRunsOutWhileReadingIsTimedOut(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	g := aGuest()
	steps := g.steps()
	read := steps.ReadFile
	steps.ReadFile = func(ctx context.Context, checkout, commit, name string) ([]byte, error) {
		cancel()

		return read(ctx, checkout, commit, name)
	}

	if got := Build(ctx, aRequest(), theCheckout, steps); got !=
		(Outcome{State: Failed, Reason: guesthold.RefusedTimedOut}) {
		t.Errorf("a bound ended during the read: Build = %+v, want unfit for its timeout", got)
	}
}
