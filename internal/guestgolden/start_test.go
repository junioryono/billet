package guestgolden

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/goldenspec"
)

// startDocker is dockerd as a workspace's start sees it: the services it was asked to bring
// up, and what it holds once they are, or an up that fails.
type startDocker struct {
	mu         sync.Mutex
	up         [][]string
	upErr      error
	containers func() []Container
}

func (d *startDocker) UpServices(_ context.Context, services []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.up = append(d.up, slices.Clone(services))

	return d.upErr
}

func (d *startDocker) Containers(context.Context) ([]Container, error) {
	return d.containers(), nil
}

// aStartedStack is the stack declaration's containers as a workspace holds them once its
// checkout services are up: db warm and healthy, migrate exited 0 and api running, with
// what the probe answers its http check.
func aStartedStack(migrateExit int, apiState string) func() []Container {
	return func() []Container {
		return []Container{
			{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy"},
			{ID: id(2), Project: "app", Service: "migrate", State: "exited", ExitCode: migrateExit},
			{ID: id(3), Project: "app", Service: "api", State: apiState},
		}
	}
}

func startSteps(d *startDocker, probe bool, written *[]StackStatus) StartSteps {
	return StartSteps{
		Docker: func(goldenspec.Compose, string) StartDocker { return d },
		Run:    func(context.Context, []string, string) error { return errors.New("no start.argv was declared") },
		Probe:  func(context.Context, goldenspec.Health) bool { return probe },
		Write:  func(s StackStatus) error { *written = append(*written, s); return nil },
		Poll:   time.Millisecond,
	}
}

// A WORKSPACE'S STACK IS STARTED FROM THE GOLDEN'S DECLARATION AND SAID, NEVER RETRIED (#518):
// its checkout services alone, none they depend on; healthy once every declared service is,
// as the declaration judges it; failed, unhealthy or timed out otherwise, naming each
// service's state, written once whatever became of it.
func TestAWorkspacesStackIsStartedAndSaid(t *testing.T) {
	t.Parallel()

	spec := aStackSpec(t)

	var written []StackStatus

	d := &startDocker{containers: aStartedStack(0, "running")}

	got := Start(t.Context(), spec, theCheckout, startSteps(d, true, &written))
	if got.State != StackHealthy || got.Services["api"] != StackHealthy || got.Services["db"] != StackHealthy ||
		got.Services["migrate"] != StackHealthy {
		t.Errorf("a stack that came up: %+v, want healthy, every service", got)
	}

	if want := [][]string{{"api", "migrate"}}; !slices.EqualFunc(d.up, want, slices.Equal[[]string]) {
		t.Errorf("the start brought up %q, want the checkout services alone", d.up)
	}

	if len(written) != 1 || written[0].State != StackHealthy {
		t.Errorf("the start wrote %+v, want its status once", written)
	}

	for name, c := range map[string]struct {
		docker *startDocker
		probe  bool
		state  string
		names  map[string]string
	}{
		"an up that fails": {&startDocker{upErr: errors.New("compose failed"), containers: aStartedStack(0, "running")},
			true, StackFailed, map[string]string{"db": StackHealthy}},
		"a one-shot that failed": {&startDocker{containers: aStartedStack(1, "running")}, true, StackUnhealthy,
			map[string]string{"migrate": StackUnhealthy, "db": StackHealthy}},
		"an api never healthy": {&startDocker{containers: aStartedStack(0, "running")}, false, StackTimedOut,
			map[string]string{"api": StackStarting, "db": StackHealthy}},
	} {
		var written []StackStatus

		spec := aStackSpec(t)
		spec.Start.Timeout = 50 * time.Millisecond

		got := Start(t.Context(), spec, theCheckout, startSteps(c.docker, c.probe, &written))
		if got.State != c.state || len(written) != 1 {
			t.Errorf("%s: %+v written %d times, want %s once", name, got, len(written), c.state)
		}

		for service, state := range c.names {
			if got.Services[service] != state {
				t.Errorf("%s: %s is %q, want %q", name, service, got.Services[service], state)
			}
		}
	}

	// A CONTAINER OF THE PROJECT NO SERVICE DECLARES is named.
	stray := &startDocker{containers: func() []Container {
		return append(aStartedStack(0, "running")(), Container{ID: id(4), Project: "app", Service: "debug",
			State: "running"})
	}}

	if got := Start(t.Context(), spec, theCheckout, startSteps(stray, true, &written)); !slices.Equal(got.Undeclared,
		[]string{"debug"}) {
		t.Errorf("a stray container: %+v, want it named undeclared", got)
	}
}

// THE GOLDEN'S DECLARATION IS RECORDED ROOT'S ALONE AND READ BACK WHOLE.
func TestAGoldensDeclarationIsRecordedAndReadBack(t *testing.T) {
	t.Parallel()

	spec := aStackSpec(t)
	path := t.TempDir() + "/lib/golden-application.json"

	if err := WriteSpec(path, spec); err != nil {
		t.Fatal(err)
	}

	got, err := ReadSpec(path)

	switch {
	case errors.Is(err, nil) && got.Compose.Project != spec.Compose.Project:
		t.Errorf("read back %+v, want the declaration recorded", got)
	case err != nil && !isRootOnlyRefusal(err):
		t.Errorf("ReadSpec: %v", err)
	}
}

// isRootOnlyRefusal is ReadSpec's refusal of a file root did not write, which a test not
// running as root makes.
func isRootOnlyRefusal(err error) bool {
	return err != nil && err.Error() == "guestgolden: the golden's declaration is not a file root alone may write"
}
