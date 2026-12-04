package guestunique

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// An application's golden carries a warm stack across a fork (#518, ADR-017): the
// containers of the services its declaration calls warm, which its build left running
// and recorded. The barrier admits them only when its hold is an application's
// (CarryStack) and the record names their exact ids; restarts each container's process
// through dockerd unless its service keeps it; and refuses a fork with any warm container
// not running, not the one recorded, or not healthy by its own check within the barrier's
// bound. Anything else of Docker's still refuses, as it always has.
//
// MEASURED (shared host, docker 29.9, 2026-12-04; ubuntu-01's guest, docker 28.0.4 and
// containerd 2.4.2, 2026-12-03): a container's processes are in
// system.slice/docker-<id>.scope and its containerd shim in containerd.service; `docker
// restart` gives a container a new init and a new shim and sets its health back to
// starting; with live-restore, docker.service's stop, cgroup kill and start keeps every
// container; a restart of containerd.service by its main process keeps every shim, and a
// kill of its cgroup ends every one.

// dockerService and containerdService are the engine's units, by their paths.
const (
	dockerService     = "system.slice/docker.service"
	containerdService = "system.slice/containerd.service"
)

// warmPoll is how often a warm container is looked at while it comes back, and
// maxStackRecord bounds the record as it is read.
const (
	warmPoll       = 500 * time.Millisecond
	maxStackRecord = 64 << 10
)

// warmStack is the record an application's build left of its warm stack: the compose
// project, and each warm service by its containers and whether its process is kept.
type warmStack struct {
	Project  string                  `json:"project"`
	Services map[string]warmServices `json:"services"`
}

type warmServices struct {
	Containers  []string `json:"containers"`
	KeepProcess bool     `json:"keep_process,omitempty"`
}

// warmContainer is one container of the stack, by its id, the service it is, its scope's
// path, and whether its process is kept.
type warmContainer struct {
	id, service, scope string
	keep               bool
}

// containers is every container of the stack, in order.
func (s *warmStack) containers() []warmContainer {
	if s == nil {
		return nil
	}

	var out []warmContainer

	for _, service := range slices.Sorted(maps.Keys(s.Services)) {
		for _, id := range s.Services[service].Containers {
			out = append(out, warmContainer{id: id, service: service, scope: scopeOf(id),
				keep: s.Services[service].KeepProcess})
		}
	}

	return out
}

// scopeOf is the path of a container's scope, where systemd puts it.
func scopeOf(id string) string { return "system.slice/docker-" + id + ".scope" }

// scope reports whether p is the scope of a container the stack names.
func (s *warmStack) scope(p string) bool {
	return slices.ContainsFunc(s.containers(), func(c warmContainer) bool { return c.scope == p })
}

// known reports whether p is a unit the barrier knows: as ever, or, with a stack, the
// engine's unit or a recorded container's scope.
func (s *warmStack) known(p string) bool {
	return knownPath(p) || (s != nil && (p == dockerService || s.scope(p)))
}

// CarryStack makes this barrier an application's golden's (#518): it reads the warm stack
// its build recorded at path, and admits that stack and nothing else of Docker's. A
// barrier never told reads none, and judges a guest running Docker as it always has.
func (b *Barrier) CarryStack(path string) { b.stackPath = path }

// errNoStack is a barrier that carries no warm stack: never told to, or told of one its
// build never recorded.
var errNoStack = errors.New("guestunique: no warm stack")

// readStack is the warm stack this barrier carries, errNoStack unless it was told to carry
// one and its build recorded one. A record that is there and cannot be read whole is
// another error, never no stack.
func (b *Barrier) readStack() (*warmStack, error) {
	if b.stackPath == "" {
		return nil, errNoStack
	}

	raw, err := readRegular(b.path(b.stackPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNoStack
	}

	if err != nil {
		return nil, fmt.Errorf("read the warm stack: %w", err)
	}

	if len(raw) > maxStackRecord {
		return nil, errors.New("the warm stack's record is past its bound")
	}

	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()

	var s warmStack
	if err := dec.Decode(&s); err != nil || dec.More() {
		return nil, errors.New("the warm stack's record is not one record")
	}

	if s.Project == "" || s.Services == nil {
		return nil, errors.New("the warm stack's record names no project")
	}

	for _, c := range s.containers() {
		if len(c.id) != 64 || strings.Trim(c.id, "0123456789abcdef") != "" || c.service == "" {
			return nil, errors.New("the warm stack's record names a container by no whole id")
		}
	}

	return &s, nil
}

// warm is what the barrier did to the warm stack, for the sweep: the scopes whose
// processes it kept, and the shims of those processes.
type warm struct {
	keptScopes map[string]bool
	keptShims  map[int]bool
}

// stackLabels refuses a stack whose containers dockerd does not hold as the record says:
// each recorded container running, labelled the recorded project and its service.
func (b *Barrier) stackLabels(ctx context.Context, s *warmStack) error {
	cs := s.containers()
	if len(cs) == 0 {
		return nil
	}

	answers, err := b.inspect(ctx, cs)
	if err != nil {
		return err
	}

	for i, c := range cs {
		a := answers[i]
		if a.project != s.Project || a.service != c.service || !a.running {
			return fmt.Errorf("the warm container of %s is not the one its build recorded, or is not running",
				c.service)
		}
	}

	return nil
}

// inspected is what the barrier reads of a container from dockerd.
type inspected struct {
	id, project, service string
	running              bool
	pid                  int
	health               string
}

// inspect asks dockerd for each container, in order: one line each, its fields separated
// by a tab, which no id, label value of compose's, state or number holds.
func (b *Barrier) inspect(ctx context.Context, cs []warmContainer) ([]inspected, error) {
	args := make([]string, 0, 4+len(cs))
	args = append(args, "inspect", "--type", "container", "--format",
		`{{.Id}}	{{index .Config.Labels "com.docker.compose.project"}}	`+
			`{{index .Config.Labels "com.docker.compose.service"}}	{{.State.Running}}	{{.State.Pid}}	`+
			`{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}`)

	for _, c := range cs {
		args = append(args, c.id)
	}

	out, err := b.output(ctx, commandBound, "docker", args...)
	if err != nil {
		return nil, fmt.Errorf("ask dockerd for the warm containers: %w", err)
	}

	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != len(cs) {
		return nil, errors.New("dockerd did not answer for every warm container")
	}

	answers := make([]inspected, len(cs))

	for i, line := range lines {
		f := strings.Split(line, "\t")
		if len(f) != 6 || f[0] != cs[i].id {
			return nil, errors.New("dockerd's answer for a warm container is not whole")
		}

		pid, err := strconv.Atoi(f[4])
		if err != nil {
			return nil, errors.New("dockerd's answer for a warm container names no process")
		}

		answers[i] = inspected{id: f[0], project: f[1], service: f[2], running: f[3] == "true", pid: pid,
			health: f[5]}
	}

	return answers, nil
}

// warmUp restarts every warm container whose process is not kept, through dockerd, and
// waits, within the barrier's bound, for every one to run on the fork: a restarted
// container's every process, and its shim, started after mark; a kept one running still;
// each healthy where it has a check of its own. It answers what it kept for the sweep, or
// refuses naming the service and its last state.
func (b *Barrier) warmUp(ctx context.Context, s *warmStack, mark uint64) (warm, error) {
	kept := warm{keptScopes: map[string]bool{}, keptShims: map[int]bool{}}
	cs := s.containers()

	if len(cs) == 0 {
		return kept, nil
	}

	var restarted []string

	for _, c := range cs {
		if !c.keep {
			restarted = append(restarted, c.id)
		}
	}

	// THROUGH DOCKERD, never a cgroup's kill: dockerd stops each and starts it again with a
	// new init and a new shim, its state on its volumes.
	if len(restarted) > 0 {
		bound := commandBound
		if deadline, ok := ctx.Deadline(); ok {
			bound = time.Until(deadline)
		}

		if _, err := b.output(ctx, bound, "docker", append([]string{"restart", "--time", "10"}, restarted...)...); err != nil {
			return kept, fmt.Errorf("restart the warm containers: %w", err)
		}
	}

	last := map[string]string{}

	for {
		ready, err := b.warmReady(ctx, cs, mark, last)
		if err == nil && ready {
			break
		}

		if err != nil {
			last["*"] = err.Error()
		}

		if ctx.Err() != nil {
			return kept, warmTimeout(cs, last)
		}

		b.sleep(warmPoll)
	}

	// WHAT THE SWEEP LEAVES of a kept container: its scope, and its shim, found as the
	// parent of its init, never by what its arguments say.
	answers, err := b.inspect(ctx, cs)
	if err != nil {
		return kept, err
	}

	for i, c := range cs {
		if !c.keep {
			continue
		}

		p, ok, err := b.statOf(answers[i].pid)
		if err != nil || !ok {
			return kept, fmt.Errorf("the kept warm container of %s has no process to keep", c.service)
		}

		kept.keptScopes[c.scope] = true
		kept.keptShims[p.ppid] = true
	}

	return kept, nil
}

// warmReady reports whether every warm container runs on the fork, noting each one's last
// state in last. A look the bound ended notes nothing: what is named is the last look
// that saw.
func (b *Barrier) warmReady(ctx context.Context, cs []warmContainer, mark uint64, last map[string]string) (bool, error) {
	answers, err := b.inspect(ctx, cs)
	if err != nil {
		return false, err
	}

	ready := true
	seen := map[string]string{}

	defer func() {
		if ctx.Err() == nil {
			maps.Copy(last, seen)
		}
	}()

	for i, c := range cs {
		a := answers[i]

		switch {
		case !a.running:
			seen[c.service] = "not running"
			ready = false
		case a.health != "none" && a.health != "healthy":
			seen[c.service] = a.health
			ready = false
		case c.keep:
			seen[c.service] = a.health
		default:
			fresh, why := b.startedSince(ctx, c, a.pid, mark)
			seen[c.service] = why

			if !fresh {
				ready = false
			}
		}
	}

	return ready, nil
}

// startedSince reports whether every process of a restarted container's scope, and the
// shim of its init, started after mark, dated by the guest's own /proc and never its wall
// clock, which the barrier steps.
func (b *Barrier) startedSince(ctx context.Context, c warmContainer, pid int, mark uint64) (bool, string) {
	init, ok, err := b.statOf(pid)
	if err != nil || !ok {
		return false, "its process cannot be read"
	}

	shim, ok, err := b.statOf(init.ppid)
	if err != nil || !ok || shim.start <= mark {
		return false, "its shim is the golden's"
	}

	procs, err := b.userProcesses(ctx, b.path(filepath.Join(cgroupRoot, c.scope)))
	if err != nil || len(procs) == 0 {
		return false, "its scope's processes cannot be read"
	}

	for _, p := range procs {
		if p.start <= mark {
			return false, "a process of the golden's still runs in it"
		}
	}

	return true, "running"
}

// warmTimeout names every warm service that did not come back, and the last state it was
// seen in.
func warmTimeout(cs []warmContainer, last map[string]string) error {
	var named []string

	for _, c := range cs {
		if state := last[c.service]; state != "healthy" && state != "running" && state != "none" {
			named = append(named, c.service+" ("+cmp.Or(state, "never seen")+")")
		}
	}

	slices.Sort(named)

	// A LOOK THAT FAILED, and nothing else, is what is named.
	if len(named) == 0 && last["*"] != "" {
		named = append(named, "dockerd ("+last["*"]+")")
	}

	return fmt.Errorf("the warm services did not come back within the barrier's bound: %s",
		strings.Join(slices.Compact(named), ", "))
}
