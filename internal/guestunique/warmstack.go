package guestunique

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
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
// not running, not the one recorded, or not healthy within the barrier's bound, by its own
// check where dockerd holds one and by the check its service declared, asked again of the
// fork's loopback. Anything else of Docker's still refuses, as it always has.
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
	// warmReserve is what the warm wait leaves of the barrier's bound for the steps after
	// it: the units that came ended, the clock, the sweep and the last looks, seconds each.
	warmReserve = 20 * time.Second
)

// warmStack is the record an application's build left of its warm stack: the compose
// project, and each warm service by its containers and whether its process is kept.
type warmStack struct {
	Project  string                  `json:"project"`
	Services map[string]warmServices `json:"services"`

	// held is each kept container's init by its id, as stackLabels found it.
	held map[string]heldInit
}

type warmServices struct {
	Containers  []string   `json:"containers"`
	Health      warmHealth `json:"health"`
	KeepProcess bool       `json:"keep_process,omitempty"`
}

// warmHealth is a warm service's declared check, as its build recorded it, each field but
// its kind told present from absent: a build writes none it does not need.
type warmHealth struct {
	Kind string  `json:"kind"`
	URL  *string `json:"url,omitempty"`
	Port *uint16 `json:"port,omitempty"`
	Code *int    `json:"code,omitempty"`
}

// maxCheckURL bounds an http check's URL as its declaration does.
const maxCheckURL = 512

// UnmarshalJSON reads a warm service strictly, as the record's own decoder cannot reach
// into it: no field it lacks, its check's neither, and none of its check's written null,
// which a build never writes and which would read as a field absent.
func (s *warmServices) UnmarshalJSON(raw []byte) error {
	var read struct {
		Containers  []string        `json:"containers"`
		Health      json.RawMessage `json:"health"`
		KeepProcess bool            `json:"keep_process,omitempty"`
	}

	// EACH KEY ONCE AND AS ITS WRITER SPELLS IT: a decoder matches a field's name whatever
	// its case, and keeps the last of two.
	if err := keysOnce(raw, "containers", "health", "keep_process"); err != nil {
		return err
	}

	if err := strictJSON(raw, &read); err != nil {
		return err
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(read.Health, &fields); err != nil {
		return err
	}

	if err := keysOnce(read.Health, "kind", "url", "port", "code"); err != nil {
		return err
	}

	for _, value := range fields {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return errors.New("a warm service's check has a field written null")
		}
	}

	var health warmHealth
	if err := strictJSON(read.Health, &health); err != nil {
		return err
	}

	*s = warmServices{Containers: read.Containers, Health: health, KeepProcess: read.KeepProcess}

	return nil
}

// keysOnce refuses a JSON object that names a key twice, which a decoder reads as its last,
// or, given names, a key not spelled exactly as one of them, which a decoder matches
// whatever its case.
func keysOnce(raw []byte, names ...string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))

	if open, err := dec.Token(); err != nil || open != json.Delim('{') {
		return errors.New("a warm stack's record is not an object")
	}

	seen := map[string]bool{}

	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}

		name, ok := key.(string)
		if !ok || seen[name] || (len(names) > 0 && !slices.Contains(names, name)) {
			return errors.New("a warm stack's record names a key twice, or one it has not")
		}

		seen[name] = true

		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return err
		}
	}

	return nil
}

// strictJSON decodes raw into v whole: one value, no field v lacks.
func strictJSON(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	if err := dec.Decode(v); err != nil {
		return err
	}

	if !errors.Is(dec.Decode(&struct{}{}), io.EOF) {
		return errors.New("more than one value")
	}

	return nil
}

// onLoopback reports whether an http check's URL names the guest's loopback as its host,
// as its declaration must; the probe holds it to the declaration's whole grammar.
func onLoopback(raw string) bool {
	rest, ok := strings.CutPrefix(raw, "http://")
	if !ok {
		return false
	}

	for _, host := range []string{"127.0.0.1", "localhost"} {
		if after, ok := strings.CutPrefix(rest, host); ok && (after == "" || after[0] == ':' || after[0] == '/') {
			return true
		}
	}

	return false
}

// The kinds of check a warm service is judged by in a fork: compose's, which dockerd runs
// as the container's own, and an http or a tcp check of the guest's loopback, which the
// barrier asks.
const (
	healthCompose = "compose"
	healthHTTP    = "http"
	healthTCP     = "tcp"
)

// compose reports whether h is compose's own check and nothing else.
func (h warmHealth) compose() bool {
	return h.Kind == healthCompose && h.URL == nil && h.Port == nil && h.Code == nil
}

// asked reports whether h is a check the barrier asks itself, and whole: an http check by
// its URL, an http:// one on the loopback in its bound (which the probe holds to the
// declaration's whole grammar), or a tcp check by its port.
func (h warmHealth) asked() bool {
	switch {
	case h.Code != nil:
		return false
	case h.Kind == healthHTTP:
		return h.Port == nil && h.URL != nil && onLoopback(*h.URL) && len(*h.URL) <= maxCheckURL
	case h.Kind == healthTCP:
		return h.URL == nil && h.Port != nil && *h.Port != 0
	}

	return false
}

// probe is the check h asks, for a Prober.
func (h warmHealth) probe() Probe {
	p := Probe{Kind: h.Kind}

	if h.URL != nil {
		p.URL = *h.URL
	}

	if h.Port != nil {
		p.Port = *h.Port
	}

	return p
}

// Probe is a warm service's declared check of the guest's loopback, which a fork's barrier
// asks again before the fork is released: an http check by its URL, or a tcp check by its
// port. A Prober answers whether it passed once, asked now.
type Probe struct {
	Kind string
	URL  string
	Port uint16
}

// A Prober asks one Probe once and answers whether it passed.
type Prober func(ctx context.Context, p Probe) bool

// warmContainer is one container of the stack, by its id, the service it is, its scope's
// path, the check its service declared, and whether its process is kept.
type warmContainer struct {
	id, service, scope string
	health             warmHealth
	keep               bool
	// held is a kept container's init as the barrier first saw it, before the engine was
	// started again: the process every later look requires, never one that replaced it.
	held heldInit
}

// heldInit is a kept container's init, by its pid and its start.
type heldInit struct {
	pid   int
	start uint64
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
				health: s.Services[service].Health, keep: s.Services[service].KeepProcess, held: s.held[id]})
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
// its build recorded at path, admits that stack and nothing else of Docker's, and asks a
// warm service's declared http or tcp check through probe. A barrier never told reads
// none, and judges a guest running Docker as it always has.
func (b *Barrier) CarryStack(path string, probe Prober) {
	b.stackPath, b.probe = path, probe
}

// errNoStack is a barrier that carries no warm stack: never told to.
var errNoStack = errors.New("guestunique: no warm stack")

// readStack is the warm stack this barrier carries, errNoStack unless it was told to carry
// one. A record it was told of that is not there, or cannot be read whole, is another error,
// never no stack.
func (b *Barrier) readStack() (*warmStack, error) {
	if b.stackPath == "" {
		return nil, errNoStack
	}

	// TOLD TO CARRY ONE, ITS RECORD IS THERE: every application's build that is built writes
	// one, a stack of no warm service among them, so one missing is no stack that may be
	// judged as no stack.
	raw, err := readRegular(b.path(b.stackPath))
	if err != nil {
		return nil, fmt.Errorf("read the warm stack: %w", err)
	}

	if len(raw) > maxStackRecord {
		return nil, errors.New("the warm stack's record is past its bound")
	}

	// EVERY KEY ONCE AND AS ITS BUILD SPELLS IT, the services' names among them: a decoder
	// matches a field whatever its case, and keeps the last of two.
	var top struct {
		Project  string          `json:"project"`
		Services json.RawMessage `json:"services"`
	}

	if keysOnce([]byte(raw), "project", "services") != nil || strictJSON([]byte(raw), &top) != nil {
		return nil, errors.New("the warm stack's record is not one record")
	}

	s := warmStack{Project: top.Project}

	if keysOnce(top.Services) != nil || json.Unmarshal(top.Services, &s.Services) != nil {
		return nil, errors.New("the warm stack's record is not one record")
	}

	if s.Project == "" || s.Services == nil {
		return nil, errors.New("the warm stack's record names no project")
	}

	for name, service := range s.Services {
		if name == "" || len(service.Containers) == 0 {
			return nil, errors.New("the warm stack's record names a service with no container")
		}

		// A CHECK THE FORK CAN ASK AGAIN, and a barrier able to ask it: a warm service the
		// barrier cannot judge healthy is never released as one.
		if !service.Health.compose() && (!service.Health.asked() || b.probe == nil) {
			return nil, fmt.Errorf("the warm stack's record names %s by no check this barrier can ask", name)
		}
	}

	seen := map[string]bool{}

	for _, c := range s.containers() {
		if seen[c.id] {
			return nil, errors.New("the warm stack's record names a container twice")
		}

		seen[c.id] = true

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
// each recorded container running, labelled the recorded project and its service, and each
// kept one's init the one its golden recorded as it was captured (KeepWarm). It records
// those inits, which every later look requires.
func (b *Barrier) stackLabels(ctx context.Context, s *warmStack) error {
	cs := s.containers()
	if len(cs) == 0 {
		return nil
	}

	answers, err := b.inspect(ctx, cs)
	if err != nil {
		return err
	}

	s.held = map[string]heldInit{}

	for i, c := range cs {
		a := answers[i]
		if a.project != s.Project || a.service != c.service || !a.running {
			return fmt.Errorf("the warm container of %s is not the one its build recorded, or is not running",
				c.service)
		}

		if !c.keep {
			continue
		}

		init, ok, err := b.statOf(a.pid)
		if err != nil || !ok {
			return fmt.Errorf("the kept warm container of %s has no process to keep", c.service)
		}

		s.held[c.id] = heldInit{pid: a.pid, start: init.start}

		// THE ONE ITS GOLDEN CAPTURED, never the one this fork found first: a process its
		// engine started in its place between the restore and this look would otherwise be
		// what every later look holds it to.
		if captured, ok := b.captured[c.id]; !ok || captured != s.held[c.id] {
			return fmt.Errorf("%w: %s", errKeptGone, c.service)
		}
	}

	return nil
}

// KeepBound bounds what an application's build's claim waits for its kept warm containers
// to be read (KeepWarm), well within the exchange's bound on its node; keepPoll is how
// often a read that failed is made again within it.
const (
	KeepBound = 3 * time.Second
	keepPoll  = 250 * time.Millisecond
)

// KeepWarm records each kept warm container's init, by its pid and its start, as an
// application's golden is about to be captured (#518): asked as its build's guest answers
// its claim, the last exchange before its capture, so every fork holds in its memory the
// process its golden captured, and refuses one its engine started in its place before the
// fork first looked or since. A barrier carrying no stack records that it keeps none. An
// error is a record not made, and its claim is then none, so nothing is captured that no
// fork could check.
func (b *Barrier) KeepWarm(ctx context.Context) error {
	b.captured = nil

	stack, err := b.readStack()
	if errors.Is(err, errNoStack) {
		b.captured = map[string]heldInit{}

		return nil
	}

	if err != nil {
		return err
	}

	var kept []warmContainer

	for _, c := range stack.containers() {
		if c.keep {
			kept = append(kept, c)
		}
	}

	// READ AGAIN WITHIN ITS BOUND, its own whatever its caller's: a claim refused fails its
	// build for good, so one dockerd was slow to answer is asked again, and only one that
	// never reads whole is refused.
	ctx, cancel := context.WithTimeout(ctx, KeepBound)
	defer cancel()

	for {
		captured, err := b.keptInits(ctx, kept)
		if err == nil {
			b.captured = captured

			return nil
		}

		if ctx.Err() != nil {
			return err
		}

		b.sleep(keepPoll)

		if ctx.Err() != nil {
			return err
		}
	}
}

// keptInits reads each kept container's init, by its pid and its start, once.
func (b *Barrier) keptInits(ctx context.Context, kept []warmContainer) (map[string]heldInit, error) {
	captured := map[string]heldInit{}

	if len(kept) == 0 {
		return captured, nil
	}

	answers, err := b.inspect(ctx, kept)
	if err != nil {
		return nil, err
	}

	for i, c := range kept {
		init, ok, err := b.statOf(answers[i].pid)
		if !answers[i].running || err != nil || !ok {
			return nil, fmt.Errorf("the kept warm container of %s has no process to keep", c.service)
		}

		captured[c.id] = heldInit{pid: answers[i].pid, start: init.start}
	}

	return captured, nil
}

// inspected is what the barrier reads of a container from dockerd.
type inspected struct {
	id, project, service string
	running              bool
	// status is dockerd's word for the container's state: running, paused, exited, and so on.
	status string
	pid    int
	health string
}

// inspect asks dockerd for each container, in order, read from its JSON: a template
// fails on a field a container does not have (State.Health, for one with no check of its
// own, measured on the shared host's docker 29.9, 2026-12-04).
func (b *Barrier) inspect(ctx context.Context, cs []warmContainer) ([]inspected, error) {
	args := make([]string, 0, 3+len(cs))
	args = append(args, "inspect", "--type", "container")

	for _, c := range cs {
		args = append(args, c.id)
	}

	out, err := b.output(ctx, commandBound, "docker", args...)
	if err != nil {
		return nil, fmt.Errorf("ask dockerd for the warm containers: %w", err)
	}

	var read []struct {
		ID     string `json:"Id"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		State struct {
			Status string `json:"Status"`
			Pid    int    `json:"Pid"`
			Health *struct {
				Status string `json:"Status"`
			} `json:"Health"`
		} `json:"State"`
	}

	if err := json.Unmarshal([]byte(out), &read); err != nil || len(read) != len(cs) {
		return nil, errors.New("dockerd did not answer for every warm container")
	}

	answers := make([]inspected, len(cs))

	for i := range read {
		r := &read[i]
		if r.ID != cs[i].id {
			return nil, errors.New("dockerd's answer for a warm container is not whole")
		}

		health := "none"
		if r.State.Health != nil {
			health = r.State.Health.Status
		}

		answers[i] = inspected{id: r.ID, project: r.Config.Labels["com.docker.compose.project"],
			service: r.Config.Labels["com.docker.compose.service"], running: r.State.Status == "running",
			status: r.State.Status, pid: r.State.Pid,
			health: health}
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

	// A BOUND OF ITS OWN, leaving the barrier the time its later steps take: a stack slower
	// than that is named as slow, never refused for a step it left no time for.
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc

		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-warmReserve))
		defer cancel()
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

		if _, err := b.output(ctx, bound, "docker", append([]string{"restart", "--timeout", "10"}, restarted...)...); err != nil {
			return kept, fmt.Errorf("restart the warm containers: %w", err)
		}
	}

	last := map[string]string{}

	var answers []inspected

	for {
		ready, seen, err := b.warmReady(ctx, cs, mark, last)
		if err == nil && ready {
			answers = seen

			break
		}

		if errors.Is(err, errKeptGone) {
			return kept, err
		}

		if err != nil {
			last["*"] = err.Error()
		}

		if ctx.Err() != nil {
			return kept, warmTimeout(cs, last)
		}

		b.sleep(warmPoll)
	}

	// WHAT THE SWEEP LEAVES of a kept container, from the look that found every one ready:
	// its scope, and its shim, found as the parent of its init, never by what its arguments
	// say.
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

// warmReady reports whether every warm container runs on the fork, with what it saw of
// each, noting each one's last state in last, by container. A look the bound ended notes
// nothing: what is named is the last look that saw.
func (b *Barrier) warmReady(ctx context.Context, cs []warmContainer, mark uint64,
	last map[string]string,
) (bool, []inspected, error) {
	answers, err := b.inspect(ctx, cs)
	if err != nil {
		return false, nil, err
	}

	ready := true
	seen := map[string]string{}
	probed := map[string]bool{}

	defer func() {
		if ctx.Err() == nil {
			maps.Copy(last, seen)
		}
	}()

	for i, c := range cs {
		state, ok := b.warmState(ctx, c, answers[i], mark, probed)
		seen[c.id] = state

		if !ok {
			ready = false
		}

		if state == keptGone {
			return false, answers, fmt.Errorf("%w: %s", errKeptGone, c.service)
		}
	}

	return ready, answers, nil
}

// keptGone is a kept container whose process is not the one the barrier first saw, which
// nothing brings back: errKeptGone refuses the fork at once rather than at its bound.
const keptGone = "its kept process is gone"

var errKeptGone = errors.New("a warm container's kept process is gone")

// warmState judges one warm container from what dockerd answered of it: running; healthy
// where dockerd holds a check of its own, and holding one where its service declared
// compose's; a restarted one's processes and shim the fork's; and its service's declared
// http or tcp check passing, asked now, once a look for every container of the service.
// It answers the state it names the container by, and whether it is ready.
func (b *Barrier) warmState(ctx context.Context, c warmContainer, a inspected, mark uint64,
	probed map[string]bool,
) (string, bool) {
	if !a.running {
		// A KEPT CONTAINER WHOSE PROCESS ENDED, which no later look brings back: one paused
		// may resume the very process, and is waited for.
		if c.keep && slices.Contains([]string{"exited", "dead", "restarting", "removing", "created"}, a.status) {
			return keptGone, false
		}

		return "not running", false
	}

	// THE PROCESS KEPT, by its pid and its start, before anything else is asked of it: one
	// its engine started in its place has none of what keep_process keeps, and nothing
	// brings that back, however its health reads.
	if c.keep {
		init, ok, err := b.statOf(a.pid)
		if err != nil || !ok || c.held.pid == 0 || a.pid != c.held.pid || init.start != c.held.start {
			return keptGone, false
		}
	}

	switch {
	case a.health != "none" && a.health != "healthy":
		return a.health, false
	case c.health.Kind == healthCompose && a.health != "healthy":
		return "no check of its own", false
	}

	state := "running"

	if !c.keep {
		if fresh, why := b.startedSince(ctx, c, a.pid, mark); !fresh {
			return why, false
		}
	}

	if c.health.asked() {
		passed, asked := probed[c.service]
		if !asked {
			passed = b.probe != nil && b.probe(ctx, c.health.probe())
			probed[c.service] = passed
		}

		if !passed {
			return "its " + c.health.Kind + " check failing", false
		}
	}

	return state, true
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
		if state := last[c.id]; state != "healthy" && state != "running" && state != "none" {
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

// accountBound bounds how long the release goes on looking, after a look that was not clean,
// for what a shim or containerd runs for a moment (a healthcheck's exec) to leave
// containerd's unit; a clean look is taken whenever it comes, and accountPoll is how often
// the unit is read again meanwhile.
const (
	accountBound = 5 * time.Second
	accountPoll  = 100 * time.Millisecond
)

// warmFinal refuses unless the warm stack is the fork's as it is released, from one look at
// dockerd: every warm container running, healthy by its own check and by its service's
// declared one, a restarted one's every process and shim dated after mark; and
// containerd's unit, every
// cgroup below it included, holding nothing but its main process and those containers'
// shims. A process there that is neither is waited for to leave, within accountBound, since
// a shim runs a healthcheck's exec in its own cgroup; one still there is refused, never
// judged by its parent, which a shim adopts as a subreaper whatever it was.
func (b *Barrier) warmFinal(ctx context.Context, s *warmStack, mark uint64) error {
	cs := s.containers()
	begun := time.Now()

	// BOUNDED BY WHAT PASSED, and by what was slept.
	for waited := time.Duration(0); ; waited += accountPoll {
		stray, err := b.warmLook(ctx, cs, mark)
		if err != nil {
			return err
		}

		if stray == 0 {
			return nil
		}

		if waited >= accountBound || b.since(begun) >= accountBound || ctx.Err() != nil {
			if stray < 0 {
				return errors.New("containerd's unit changed under every look at it")
			}

			return fmt.Errorf("containerd's unit runs process %d, which is neither its main process nor a warm "+
				"container's shim", stray)
		}

		b.sleep(accountPoll)
	}
}

// warmLook is one look at the warm stack: refused unless every warm container is ready, and
// the first process in containerd's unit that is neither its main process nor one of their
// shims, zero for none, or -1 for a unit that changed while it was walked.
func (b *Barrier) warmLook(ctx context.Context, cs []warmContainer, mark uint64) (int, error) {
	allowed := map[int]bool{}

	if len(cs) > 0 {
		last := map[string]string{}

		ready, answers, err := b.warmReady(ctx, cs, mark, last)
		if err != nil {
			return 0, err
		}

		if !ready {
			return 0, warmTimeout(cs, last)
		}

		// THE SHIMS OF THIS LOOK'S INITS, read from the same answer that found them ready.
		for _, a := range answers {
			init, ok, err := b.statOf(a.pid)
			if err != nil || !ok {
				return 0, errors.New("a warm container's process cannot be read")
			}

			allowed[init.ppid] = true
		}
	}

	shown, err := b.output(ctx, commandBound, "systemctl", "show", "--property=MainPID", "--value", "containerd.service")
	if err != nil {
		return 0, fmt.Errorf("ask containerd's main process: %w", err)
	}

	main, err := strconv.Atoi(strings.TrimSpace(shown))
	if err != nil || main <= 0 {
		return 0, errors.New("containerd's main process cannot be told")
	}

	allowed[main] = true

	// EVERY CGROUP OF THE UNIT, its own and every one below it, BY WHAT EACH LISTS: a pid
	// listed and not allowed makes the look unclean whether or not it is still there, since
	// one that forked and ended between the listing and a read of it leaves a child the
	// listing never named; and a cgroup below gone while it was walked does too. Only a look
	// that lists nothing else is clean.
	unit := b.path(filepath.Join(cgroupRoot, containerdService))

	var stray int

	err = filepath.WalkDir(unit, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path != unit {
			stray = -1

			return fs.SkipAll
		}

		if err != nil {
			return err
		}

		if !d.IsDir() || stray != 0 {
			return nil
		}

		listed, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if errors.Is(err, fs.ErrNotExist) && path != unit {
			stray = -1

			return fs.SkipAll
		}

		if err != nil {
			return err
		}

		for _, field := range strings.Fields(string(listed)) {
			pid, err := strconv.Atoi(field)
			if err != nil {
				return errors.New("a cgroup lists a process that is not a number")
			}

			if !allowed[pid] {
				stray = pid

				return fs.SkipAll
			}
		}

		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("read containerd's processes: %w", err)
	}

	return stray, nil
}
