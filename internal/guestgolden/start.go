package guestgolden

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/goldenspec"
)

// SpecPath is where an application's build records the declaration its golden was built
// from, canonical (#518): a workspace restored from the golden starts its stack from this,
// never from its own checkout's declaration, which the owner's ref may have changed.
const SpecPath = "/var/lib/billet/golden-application.json"

// StatusPath is where a workspace's start writes what became of its stack: the guest's own
// word, which shows and decides nothing.
const StatusPath = "/run/billet/stack.json"

// The states a workspace's stack is said to be in, and a service in it.
const (
	StackHealthy   = "healthy"
	StackUnhealthy = "unhealthy"
	StackFailed    = "failed"
	StackTimedOut  = "timed_out"
	StackStarting  = "starting"
)

// StackStatus is what became of a workspace's stack: its state, each declared service's,
// and every container of the project no service declares.
type StackStatus struct {
	State      string            `json:"state"`
	Services   map[string]string `json:"services,omitempty"`
	Undeclared []string          `json:"undeclared,omitempty"`
	// Seconds is how long the start took, from its beginning to what it says.
	Seconds float64 `json:"seconds"`
}

// StartDocker is what a workspace's start asks of its guest's dockerd.
type StartDocker interface {
	// UpServices starts the named services, and none they depend on.
	UpServices(ctx context.Context, services []string) error
	// Containers is every container dockerd holds: an error is could-not-tell, never none.
	Containers(ctx context.Context) ([]Container, error)
}

// StartSteps is what starting a workspace's stack does in its guest, each a function so a
// test runs it without one.
type StartSteps struct {
	// Docker is the guest's dockerd, as compose names the declared project in checkout.
	Docker func(compose goldenspec.Compose, checkout string) StartDocker
	// Run starts the declaration's start.argv in checkout as the workspace's account, and
	// does not wait for it: what it starts runs on in the workspace.
	Run func(ctx context.Context, argv []string, checkout string) error
	// Probe asks one http or tcp check of the guest's loopback once.
	Probe func(ctx context.Context, h goldenspec.Health) bool
	// Write writes the status where the guest's word is kept.
	Write func(StackStatus) error
	// Now and Poll are the clock and how often the stack is looked at; zero is time.Now and
	// a second.
	Now  func() time.Time
	Poll time.Duration
}

// Start starts a workspace's checkout services from the golden's declaration (#518): its
// start.argv as the workspace's account, or compose's up of the checkout services and none
// they depend on, then waits, within start.timeout, for every declared service to be
// healthy as the declaration judges it, and writes what became of it. It never retries,
// and what it says is the guest's word: a stack that failed or never came up leaves the
// workspace as it is, its shell and its agent included, and names the services that did
// not.
func Start(ctx context.Context, spec goldenspec.Spec, checkout string, s StartSteps) StackStatus {
	began := s.clock()

	status := s.start(ctx, spec, checkout)
	status.Seconds = s.clock().Sub(began).Seconds()

	if s.Write != nil {
		_ = s.Write(status) //nolint:errcheck // nothing reads what could not be written, and nothing waits on it
	}

	return status
}

func (s StartSteps) start(ctx context.Context, spec goldenspec.Spec, checkout string) StackStatus {
	if s.Docker == nil || s.Run == nil || s.Probe == nil {
		return StackStatus{State: StackFailed}
	}

	d := s.Docker(spec.Compose, checkout)
	if d == nil {
		return StackStatus{State: StackFailed}
	}

	ctx, cancel := context.WithTimeout(ctx, spec.Start.Timeout)
	defer cancel()

	var err error

	if len(spec.Start.Argv) > 0 {
		err = s.Run(ctx, spec.Start.Argv, checkout)
	} else if services := spec.CheckoutServices(); len(services) > 0 {
		err = d.UpServices(ctx, services)
	}

	// THE LAST LOOK THAT SAW, which a deadline's status names: what the stack was when the
	// start's own bound ran out, never a look made past it.
	last := StackStatus{}

	if err != nil {
		if ctx.Err() != nil {
			last.State = StackTimedOut

			return last
		}

		var seen StackStatus

		if containers, err := d.Containers(ctx); err == nil {
			seen = s.statusOf(ctx, spec, containers)
		}

		// A LOOK THAT RAN PAST THE START'S BOUND says the bound, and names nothing it saw.
		if ctx.Err() != nil {
			return StackStatus{State: StackTimedOut}
		}

		seen.State = StackFailed

		return seen
	}

	for {
		if containers, err := d.Containers(ctx); err == nil {
			// ONE OBSERVATION decides both the stack's state and each service's: every check is
			// asked once, so the two never disagree.
			status := s.statusOf(ctx, spec, containers)

			// A LOOK THAT RAN PAST THE START'S BOUND decides nothing: the bound is what is
			// said, with the last look made within it.
			if ctx.Err() != nil {
				last.State = StackTimedOut

				return last
			}

			last = status

			switch {
			case status.State != "":
				return status
			case everyHealthy(status):
				status.State = StackHealthy

				return status
			}
		}

		pause := time.NewTimer(s.poll())

		select {
		case <-ctx.Done():
			pause.Stop()

			last.State = StackTimedOut

			return last
		case <-pause.C:
		}
	}
}

// everyHealthy reports whether every declared service is healthy in status.
func everyHealthy(status StackStatus) bool {
	for _, state := range status.Services {
		if state != StackHealthy {
			return false
		}
	}

	return true
}

func (s StartSteps) poll() time.Duration {
	if s.Poll > 0 {
		return s.Poll
	}

	return stackPoll
}

// statusOf is each declared service's state, as the declaration judges it from containers
// and one ask of each check, and every container of the project no service declares; its
// State is unhealthy when a service is one that will never be healthy, else empty.
func (s StartSteps) statusOf(ctx context.Context, spec goldenspec.Spec, containers []Container) StackStatus {
	status := StackStatus{Services: map[string]string{}}
	probe := StackSteps{Probe: s.Probe}

	for _, name := range spec.ServiceNames() {
		healthy, why := judgeHealth(ctx, spec, []string{name}, time.Time{}, containers, probe)

		switch {
		case why != "":
			status.Services[name] = StackUnhealthy
			status.State = StackUnhealthy
		case healthy:
			status.Services[name] = StackHealthy
		default:
			status.Services[name] = StackStarting
		}
	}

	for i := range containers {
		c := &containers[i]
		if _, declared := spec.Services[c.Service]; c.Project == spec.Compose.Project && !declared {
			status.Undeclared = append(status.Undeclared, c.Service)
		}
	}

	slices.Sort(status.Undeclared)
	status.Undeclared = slices.Compact(status.Undeclared)

	return status
}

func (s StartSteps) clock() time.Time {
	if s.Now == nil {
		return time.Now()
	}

	return s.Now()
}

// WriteSpec records the declaration a golden was built from at path, canonical and root's
// alone, whole or not at all.
func WriteSpec(path string, spec goldenspec.Spec) error {
	raw, err := spec.Encode()
	if err != nil {
		return err
	}

	return install(path, 0o700, 0o600, raw)
}

// ReadSpec reads the declaration a golden was built from: a regular file at path, no link
// followed, root's and written by root alone, holding one canonical declaration.
func ReadSpec(path string) (goldenspec.Spec, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return goldenspec.Spec{}, fmt.Errorf("guestgolden: read the golden's declaration: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return goldenspec.Spec{}, fmt.Errorf("guestgolden: read the golden's declaration: %w", err)
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || st.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
		return goldenspec.Spec{}, errors.New("guestgolden: the golden's declaration is not a file root alone may write")
	}

	raw, err := io.ReadAll(io.LimitReader(f, goldenspec.MaxEncoded+1))
	if err != nil {
		return goldenspec.Spec{}, fmt.Errorf("guestgolden: read the golden's declaration: %w", err)
	}

	if len(raw) > goldenspec.MaxEncoded {
		return goldenspec.Spec{}, errors.New("guestgolden: the golden's declaration is past its bound")
	}

	return goldenspec.Decode(raw)
}

// WriteStatus writes a workspace's stack's status at path, whole, readable by the
// workspace's account: the guest's word, for it and its tools.
func WriteStatus(path string, status StackStatus) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}

	return install(path, 0o755, 0o644, append(raw, '\n'))
}

// install writes raw at path with mode, its directory made with dirMode, whole or not at all.
func install(path string, dirMode, mode os.FileMode, raw []byte) error {
	dir := filepath.Dir(path)
	if err := (durablefile.Installer{}).MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("guestgolden: make %s: %w", dir, err)
	}

	_, err := durablefile.Installer{}.Install(dir, filepath.Base(path), mode, func(w io.Writer) error {
		_, err := w.Write(raw)

		return err
	})
	if err != nil {
		return fmt.Errorf("guestgolden: write %s: %w", path, err)
	}

	return nil
}
