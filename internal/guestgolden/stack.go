package guestgolden

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guesthold"
)

// StackPath is where a build's guest records the warm stack its golden carries: root's
// alone, read by the barrier of every fork of it.
const StackPath = "/var/lib/billet/golden-stack.json"

// stackPoll is how often the build looks at its stack while it waits for it.
const stackPoll = time.Second

// Container is one container dockerd holds, as the build judges it: what compose labelled
// it, its state, and what its host configuration gives it of the guest.
type Container struct {
	ID string
	// Project and Service are its compose labels, empty for a container compose did not
	// make.
	Project, Service string
	// State is docker's (running, exited, ...), ExitCode an exited one's, and Health its
	// own healthcheck's status, empty for one with none.
	State    string
	ExitCode int
	Health   string
	// HealthAt is when the last probe of its own healthcheck began, zero for one that never
	// probed or whose last probe failed.
	HealthAt time.Time
	// OneOff is a container `docker compose run` made, never a service's own.
	OneOff bool
	// Privileged, the host namespaces it shares, the capabilities added, the devices it is
	// given (by path, by request or by a cgroup rule), its confinement turned off, and a
	// cgroup parent of its own: what a warm container may have none of.
	Privileged   bool
	HostPID      bool
	HostIPC      bool
	HostNetwork  bool
	HostUTS      bool
	HostUserns   bool
	HostCgroupns bool
	CapAdd       []string
	Devices      int
	Unconfined   bool
	CgroupParent string
	// Mounts is every mount: a warm container's are plain local volumes alone.
	Mounts []Mount
}

// Mount is one mount of a container: its type and, for a volume, its driver and how many
// options the volume was made with.
type Mount struct {
	Type    string
	Driver  string
	Options int
}

// plainVolume reports whether m is a volume of the local driver made with no option: never
// a local volume binding a path (driver_opts o=bind), a remote mount, or another driver's.
func plainVolume(m Mount) bool { return m.Type == "volume" && m.Driver == "local" && m.Options == 0 }

// givesNothing reports whether c is given nothing of the guest's.
func givesNothing(c *Container) bool {
	return !c.Privileged && !c.HostPID && !c.HostIPC && !c.HostNetwork && !c.HostUTS && !c.HostUserns &&
		!c.HostCgroupns && len(c.CapAdd) == 0 && c.Devices == 0 && !c.Unconfined && c.CgroupParent == "" &&
		!slices.ContainsFunc(c.Mounts, func(m Mount) bool { return !plainVolume(m) })
}

// Docker is the build's dockerd and the application's compose project, each a call a
// test answers without one.
type Docker interface {
	// Start starts dockerd, its containers kept across a restart (live-restore).
	Start(ctx context.Context) error
	// Services is every service the compose project names, as compose reads it.
	Services(ctx context.Context) ([]string, error)
	// Up builds, pulls and starts every service.
	Up(ctx context.Context) error
	// Containers is every container dockerd holds, whoever made it: an error is
	// could-not-tell, never none.
	Containers(ctx context.Context) ([]Container, error)
	// Remove stops and removes the named services' containers.
	Remove(ctx context.Context, services []string) error
}

// StackSteps is what bringing the stack up does in the guest, each a function so a test runs
// it without one.
type StackSteps struct {
	// Checkout writes the commit into the checkout, offline (guestclone.CheckoutCommit).
	Checkout func(ctx context.Context, checkout, commit string) error
	// Docker is the guest's dockerd and the declared compose project, its files and env file
	// beneath the checkout.
	Docker func(compose goldenspec.Compose, checkout string) Docker
	// Probe judges one http or tcp health check once, on the guest's loopback.
	Probe func(ctx context.Context, h goldenspec.Health) bool
	// WarmUp runs the declaration's warm-up in the checkout as the workspace account.
	WarmUp func(ctx context.Context, argv []string, checkout string) error
	// Empty removes everything under the checkout (guestclone.EmptyCheckout).
	Empty func(checkout string) error
	// Declaration records the declaration the golden was built from (WriteSpec), which a
	// workspace restored from it starts its stack from.
	Declaration func(goldenspec.Spec) error
	// Record records the warm stack the golden carries.
	Record func(StackRecord) error
	// Poll is how often the build looks at its stack while it waits; zero is stackPoll.
	Poll time.Duration
	// Now is the clock a health check's freshness is read on; nil is time.Now.
	Now func() time.Time
}

func (s StackSteps) now() time.Time {
	if s.Now == nil {
		return time.Now()
	}

	return s.Now()
}

func (s StackSteps) poll() time.Duration {
	if s.Poll > 0 {
		return s.Poll
	}

	return stackPoll
}

// StackRecord is the warm stack a golden carries, as its build left it: the compose project,
// and each warm service by its containers, the check it is judged healthy by, and whether
// its process is kept across a fork.
type StackRecord struct {
	Project  string                  `json:"project"`
	Services map[string]StackService `json:"services"`
}

// StackService is one warm service of a StackRecord.
type StackService struct {
	Containers []string `json:"containers"`
	// Health is the service's declared check, which a fork's barrier asks again before
	// the fork is released: compose's own, or an http or tcp check of the guest's
	// loopback.
	Health      goldenspec.Health `json:"health"`
	KeepProcess bool              `json:"keep_process,omitempty"`
}

// bringUp brings the declared stack up in the guest and leaves the golden its warm part: the
// commit checked out, every compose service classified and healthy, the warm-up run, the
// checkout services removed, every container left judged, and the checkout emptied. It
// answers the build's reason, or nothing once the stack is the golden's.
//
// ONCE COMPOSE RUNS, THE GUEST'S ROOT IS THE REPOSITORY'S: what is judged here (the classes,
// the containers' privileges and mounts) catches a declaration's mistakes, not malice. What
// holds against malice is the node's side: the build's listed network, its token proved dead
// before any capture, and a fork's barrier.
func bringUp(ctx context.Context, spec goldenspec.Spec, checkout, commit string, s StackSteps) string {
	if s.Docker == nil || s.Checkout == nil || s.Probe == nil || s.WarmUp == nil || s.Empty == nil ||
		s.Declaration == nil || s.Record == nil {
		return guesthold.RefusedBuild
	}

	if err := s.Checkout(ctx, checkout, commit); err != nil {
		return failed(ctx)
	}

	d := s.Docker(spec.Compose, checkout)
	if d == nil {
		return guesthold.RefusedBuild
	}

	if err := d.Start(ctx); err != nil {
		return failed(ctx)
	}

	// EVERY SERVICE COMPOSE NAMES IS CLASSED, AND EVERY ONE CLASSED IS COMPOSE'S: a service
	// billet cannot class refuses the golden.
	named, err := d.Services(ctx)
	if err != nil {
		return failed(ctx)
	}

	slices.Sort(named)

	if !slices.Equal(slices.Compact(named), spec.ServiceNames()) {
		return guesthold.RefusedUnclassified
	}

	if err := d.Up(ctx); err != nil {
		return failed(ctx)
	}

	if why := awaitHealthySince(ctx, spec, spec.ServiceNames(), time.Time{}, d, s); why != "" {
		return why
	}

	if len(spec.Build.WarmUp) > 0 {
		if err := s.WarmUp(ctx, spec.Build.WarmUp, checkout); err != nil {
			return failed(ctx)
		}

		// STILL HEALTHY AFTER IT: a warm-up that broke a warm service leaves no golden.
		if why := awaitHealthySince(ctx, spec, spec.WarmServices(), time.Time{}, d, s); why != "" {
			return why
		}
	}

	if why := removeCheckoutServices(ctx, spec, d, s); why != "" {
		return why
	}

	// ONCE THEY ARE GONE, never as their removal begins: a probe that passed while one still
	// shut down proves nothing of the stack without it.
	removed := s.now()

	// AND THE WARM SERVICES HEALTHY STILL, without the checkout's, by a probe begun since they
	// went: docker's own status says what its last probe found, which may predate them. What
	// the golden carries is judged as it will be carried.
	if why := awaitHealthySince(ctx, spec, spec.WarmServices(), removed, d, s); why != "" {
		return why
	}

	// EVERY CONTAINER DOCKERD HOLDS, judged last, whoever made it: the warm-up may have run
	// anything.
	containers, err := d.Containers(ctx)
	if err != nil {
		return failed(ctx)
	}

	record, why := judge(spec, containers, removed)
	if why != "" {
		return why
	}

	if err := s.Empty(checkout); err != nil {
		return failed(ctx)
	}

	if err := s.Declaration(spec); err != nil {
		return failed(ctx)
	}

	if err := s.Record(record); err != nil {
		return failed(ctx)
	}

	// WITHIN ITS BOUND OR NOT AT ALL: a build that ran past its timeout is never built.
	if ctx.Err() != nil {
		return guesthold.RefusedTimedOut
	}

	return ""
}

// failed is why a step that failed failed: its bound, when the build's ended, else the
// build.
func failed(ctx context.Context) string {
	if ctx.Err() != nil {
		return guesthold.RefusedTimedOut
	}

	return guesthold.RefusedBuild
}

// awaitHealthySince waits for every service named to be healthy as the declaration judges it,
// within the build's bound: unfit as unhealthy for a one-shot that exited otherwise, or a
// service gone, and as timed out for one never healthy before the bound.
func awaitHealthySince(ctx context.Context, spec goldenspec.Spec, names []string, since time.Time, d Docker,
	s StackSteps,
) string {
	for {
		containers, err := d.Containers(ctx)
		if err == nil {
			healthy, why := judgeHealth(ctx, spec, names, since, containers, s)
			if why != "" {
				return why
			}

			if healthy {
				return ""
			}
		}

		pause := time.NewTimer(s.poll())

		select {
		case <-ctx.Done():
			pause.Stop()

			return guesthold.RefusedTimedOut
		case <-pause.C:
		}
	}
}

// judgeHealth reports whether every service named is healthy now, or why one never will be.
func judgeHealth(ctx context.Context, spec goldenspec.Spec, names []string, since time.Time,
	containers []Container, s StackSteps,
) (bool, string) {
	all := true

	for _, name := range names {
		svc := spec.Services[name]

		var own []Container

		for i := range containers {
			if containers[i].Project == spec.Compose.Project && containers[i].Service == name {
				own = append(own, containers[i])
			}
		}

		switch kind := svc.Health.Kind; {
		case kind == goldenspec.HealthNone:
			continue
		case len(own) == 0:
			all = false
		case kind == goldenspec.HealthExited:
			for i := range own {
				c := &own[i]

				switch {
				case c.State == "exited" && c.ExitCode == svc.Health.Code:
				case c.State == "exited" || c.State == "dead":
					return false, guesthold.RefusedUnhealthy
				default:
					all = false
				}
			}
		case kind == goldenspec.HealthCompose:
			for i := range own {
				c := &own[i]

				switch {
				case c.State != "running" && c.State != "created" && c.State != "restarting":
					return false, guesthold.RefusedUnhealthy
				case c.Health != "healthy" || (!since.IsZero() && !c.HealthAt.After(since)):
					all = false
				}
			}
		default:
			for i := range own {
				if own[i].State == "exited" || own[i].State == "dead" {
					return false, guesthold.RefusedUnhealthy
				}
			}

			if !s.Probe(ctx, svc.Health) {
				all = false
			}
		}
	}

	return all, ""
}

// removeCheckoutServices stops and removes every checkout service's containers, and waits for
// dockerd to hold none of them.
func removeCheckoutServices(ctx context.Context, spec goldenspec.Spec, d Docker, s StackSteps) string {
	services := spec.CheckoutServices()
	if len(services) == 0 {
		return ""
	}

	if err := d.Remove(ctx, services); err != nil {
		return failed(ctx)
	}

	for {
		containers, err := d.Containers(ctx)
		if err == nil && !slices.ContainsFunc(containers, func(c Container) bool {
			return c.Project == spec.Compose.Project && slices.Contains(services, c.Service)
		}) {
			return ""
		}

		pause := time.NewTimer(s.poll())

		select {
		case <-ctx.Done():
			pause.Stop()

			return guesthold.RefusedTimedOut
		case <-pause.C:
		}
	}
}

// judge holds every container dockerd holds to what a golden may carry: each one of the
// declared project's warm services, running, given nothing of the guest's (no privilege, no
// host namespace, no capability added, no device) and holding named volumes alone; and every
// warm service has one, each judged by compose's health healthy by a probe that passed and
// began after since. It answers the warm stack, or why the golden is unfit: a container
// billet cannot class (unclassified), or a warm one holding what it may not (warm).
func judge(spec goldenspec.Spec, containers []Container, since time.Time) (StackRecord, string) {
	record := StackRecord{Project: spec.Compose.Project, Services: map[string]StackService{}}

	for i := range containers {
		c := &containers[i]
		svc, declared := spec.Services[c.Service]
		if c.Project != spec.Compose.Project || !declared || svc.Class != goldenspec.ClassWarm || c.OneOff {
			return StackRecord{}, guesthold.RefusedUnclassified
		}

		if c.State != "running" || !givesNothing(c) {
			return StackRecord{}, guesthold.RefusedWarm
		}

		// HEALTHY BY ITS LAST PROBE, passed and begun since the checkout's went: docker's own
		// status stays healthy through failed probes until its retries run out.
		if svc.Health.Kind == goldenspec.HealthCompose && (c.Health != "healthy" || !c.HealthAt.After(since)) {
			return StackRecord{}, guesthold.RefusedUnhealthy
		}

		entry := record.Services[c.Service]
		entry.Containers = append(entry.Containers, c.ID)
		entry.Health = svc.Health
		entry.KeepProcess = svc.KeepProcess
		record.Services[c.Service] = entry
	}

	for _, name := range spec.WarmServices() {
		if _, ok := record.Services[name]; !ok {
			return StackRecord{}, guesthold.RefusedUnhealthy
		}
	}

	for _, name := range slices.Sorted(maps.Keys(record.Services)) {
		entry := record.Services[name]
		slices.Sort(entry.Containers)
		record.Services[name] = entry
	}

	return record, ""
}

// Check refuses a record no build leaves: a project, and every warm service by at least one
// container named whole and by a check a fork can ask again. A stack of checkout services
// alone leaves no warm one.
func (r StackRecord) Check() error {
	if r.Project == "" {
		return errors.New("guestgolden: a stack record names no project")
	}

	for name, s := range r.Services {
		if name == "" || len(s.Containers) == 0 {
			return errors.New("guestgolden: a stack record names a service with no container")
		}

		if !warmCheck(s.Health) {
			return errors.New("guestgolden: a stack record names a service with no check a fork can ask")
		}

		for _, id := range s.Containers {
			if len(id) != 64 || strings.Trim(id, "0123456789abcdef") != "" {
				return fmt.Errorf("guestgolden: a stack record names a container by no whole id")
			}
		}
	}

	return nil
}

// warmCheck reports whether h is a check a warm service is judged by in a fork: compose's
// own, an http check by its URL or a tcp check by its port.
func warmCheck(h goldenspec.Health) bool {
	if h.Code != 0 {
		return false
	}

	switch h.Kind {
	case goldenspec.HealthCompose:
		return h.URL == "" && h.Port == 0
	case goldenspec.HealthHTTP:
		return goldenspec.CheckLoopbackURL(h.URL) == nil && h.Port == 0
	case goldenspec.HealthTCP:
		return h.URL == "" && h.Port != 0
	}

	return false
}

// WriteStack records r at path, root's alone, whole or not at all.
func WriteStack(path string, r StackRecord) error {
	if err := r.Check(); err != nil {
		return err
	}

	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := (durablefile.Installer{}).MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("guestgolden: make the stack record's directory: %w", err)
	}

	_, err = durablefile.Installer{}.Install(dir, filepath.Base(path), 0o600, func(w io.Writer) error {
		_, err := w.Write(raw)

		return err
	})
	if err != nil {
		return fmt.Errorf("guestgolden: record the stack: %w", err)
	}

	return nil
}
