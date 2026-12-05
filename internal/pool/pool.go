// Package pool orders Firecracker hosts from rented bare metal, or from probed
// nested-virtualisation types, ahead of demand (ADR-030). The control plane runs it,
// because it holds the demand.
//
// AN ORDER IS COMMITTED BEFORE ITS SOURCE IS ASKED, with the scope its source orders
// in, and read back with Find before anything else is done about it, so an order whose
// answer was lost is never placed twice, nor read back somewhere a changed config
// points. A resend happens only inside the source's own deduplication window from the
// order's first attempt; past it, the order is uncertain and a person decides. A resend
// the source refuses proves nothing about the first attempt, so it is uncertain too.
//
// NOTHING IS ORDERED ON AN ARCHITECTURE WHILE ANY ORDER THERE IS UNKNOWN (being
// ordered, or uncertain): it may hold a host the floor or the demand already counts.
// Growth for demand orders as many hosts as the waiting work needs where a choice's
// size is measured, less what the hosts on their way and those joined too recently for
// the demand read to have seen them will take (#1030); otherwise it is one host at a
// time, for each choice's part of the work, while one is coming for it, because a host
// takes minutes to join. The floor is kept otherwise.
//
// A HOST JOINS FROM ITS ORDER (ADR-030): every send mints a token bound to the order,
// the admission links the order to the node that joined from it, and an order whose
// tokens all lapsed with nothing joined is held for a person, as is one whose join the
// source contradicted. A held order still holds its host and is no longer on its way.
//
// THE POOL SHRINKS ONLY BY DRAIN. With server.pool.idle_after set, a step asks for the
// release of one joined host per architecture that has held nothing for that long, when
// the architecture is above its floor, nothing is on its way, and no work waits there
// that a host of that host's own choice could place, nor any that could not be told;
// the release then takes the host out of placement and seals it only on proof it holds
// nothing, as a person's would. A timer proposes; only the proof releases (ADR-030).
package pool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/hostsource"
	"github.com/junioryono/billet/internal/releaseproof"
)

// DefaultTokenLife is how long an ordered host's join token lives: past any measured
// lead time, short enough that a token nobody used is soon worth nothing.
const DefaultTokenLife = 2 * time.Hour

// DefaultDemandFreshness is the oldest a tier's capacity report may be and still be
// read as its demand: a report a listener has not refreshed is a previous controller's,
// or a listener that stopped, and says nothing about now.
const DefaultDemandFreshness = 5 * time.Minute

// ErrDemandUnknown is demand that could not be read: a tier with no fresh report.
var ErrDemandUnknown = errors.New("pool: a Firecracker tier's demand cannot be read")

// Ledger is what the pool reads and writes of the ledger.
type Ledger interface {
	RecordPoolOrder(ctx context.Context, o alloc.PoolOrder) error
	PoolOrders(ctx context.Context) ([]alloc.PoolOrder, error)
	PoolOrderPlaced(ctx context.Context, id, hostID string) error
	PoolOrderUncertain(ctx context.Context, id, reason string) error
	UncertainPoolOrderFound(ctx context.Context, id, hostID string) error
	PoolOrderRefused(ctx context.Context, id, reason string) error
	NewPoolJoinToken(ctx context.Context, order string, ttl time.Duration) (string, error)
	HoldLapsedPoolJoins(ctx context.Context) (int, error)
	SealPoolRelease(ctx context.Context, order string) (releaseproof.Proof, error)
	PoolReleaseProof(ctx context.Context, order string) (releaseproof.Proof, error)
	PoolOrderReleased(ctx context.Context, id string) error
	PoolOrderGone(ctx context.Context, id string) error
	CapacityReports(ctx context.Context) (map[string]alloc.TierCapacity, error)
	PoolIdleHosts(ctx context.Context) ([]alloc.PoolIdleHost, error)
	PoolServingHosts(ctx context.Context) (map[config.Arch]int, error)
	ReleaseIdlePoolHost(ctx context.Context, order string, idleBefore time.Time, floor int, reason string) error
}

// Choice is one place a host may be ordered from.
type Choice struct {
	Source   string
	Shape    string
	Location string
	// VCPU and Memory are what a host of this choice offers its guests: its size less
	// what its own share was measured at (config.HostType.Offers). Zero is a size billet
	// has not measured, for which demand grows the pool one host at a time.
	VCPU   int
	Memory config.ByteSize
	// WholeVCPU and WholeMemory are the type's own size, where billet's table lists it:
	// no host of it could place a shape larger, whatever its share, which is what bounds
	// an unsized .metal type. Zero is a size billet does not know.
	WholeVCPU   int
	WholeMemory config.ByteSize
}

// Policy is one architecture's part of the pool.
type Policy struct {
	Floor   int
	Max     int
	Choices []Choice
}

// Config is what the pool is told.
type Config struct {
	Archs          map[config.Arch]Policy
	Sources        map[string]hostsource.Source
	RefusalBackoff time.Duration
	// IdleAfter is how long a joined host must have held nothing before the pool asks
	// for its release; zero, the pool never shrinks itself.
	IdleAfter time.Duration
	TokenLife time.Duration
	// DemandFreshness is the oldest a capacity report may be and still count.
	DemandFreshness time.Duration
	// Boot renders an ordered host's first boot from its order and join token.
	Boot func(order, token string) ([]byte, error)
	// Tiers are the deployment's tiers; a Firecracker tier short of hosts is
	// demand for its architecture.
	Tiers []config.Tier
	// Site is the site the pool's hosts join at, empty for none: a tier confined to
	// another site never runs on them, so its shortage is no demand of the pool's.
	Site string
	// CeilingVCPU and CeilingMemory are the deployment's ceiling (server.max_vcpu,
	// max_memory): the work the pool sizes a surge for is never more than it, since
	// the allocator buys nothing past it whatever the hosts.
	CeilingVCPU   int
	CeilingMemory config.ByteSize
}

// Pool is the scaler.
type Pool struct {
	ledger Ledger
	cfg    Config
	now    func() time.Time
	newID  func() (string, error)
	log    *slog.Logger
}

// Option configures a Pool.
type Option func(*Pool)

// WithClock replaces the clock, for a test.
func WithClock(now func() time.Time) Option { return func(p *Pool) { p.now = now } }

// WithIDs replaces how order identifiers are drawn, for a test.
func WithIDs(next func() (string, error)) Option { return func(p *Pool) { p.newID = next } }

// WithLogger replaces the logger.
func WithLogger(log *slog.Logger) Option { return func(p *Pool) { p.log = log } }

// New builds a pool. Every choice must name a source it is given.
func New(ledger Ledger, cfg Config, opts ...Option) (*Pool, error) {
	if cfg.Boot == nil {
		return nil, errors.New("pool: a pool needs a boot payload for the hosts it orders")
	}
	for arch, a := range cfg.Archs {
		for _, c := range a.Choices {
			if cfg.Sources[c.Source] == nil {
				return nil, fmt.Errorf("pool: %s orders from %s, which is not configured", arch, c.Source)
			}
		}
	}
	if cfg.TokenLife <= 0 {
		cfg.TokenLife = DefaultTokenLife
	}
	if cfg.DemandFreshness <= 0 {
		cfg.DemandFreshness = DefaultDemandFreshness
	}
	p := &Pool{ledger: ledger, cfg: cfg, now: time.Now, newID: newOrderID, log: slog.Default()}
	for _, o := range opts {
		o(p)
	}

	return p, nil
}

// Run steps the pool every interval until ctx ends. A step that fails is logged and
// the next one starts from the ledger again.
func (p *Pool) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := p.Step(ctx); err != nil && ctx.Err() == nil {
			p.log.Warn("the pool's step failed; the next one reads the ledger again", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Step reads every order back, holds for a person every placed order nothing can join
// from any more, then orders what the floor and the demand call for.
func (p *Pool) Step(ctx context.Context) error {
	var errs []error
	// A HOST WHOSE TOKENS ALL LAPSED CAN NEVER JOIN, and without a hold it would count
	// on its way forever and stop growth for demand with nothing to say why.
	if held, err := p.ledger.HoldLapsedPoolJoins(ctx); err != nil {
		errs = append(errs, err)
	} else if held > 0 {
		p.log.Warn("pool orders whose hosts can no longer join are held for a person", "held", held)
	}
	orders, err := p.ledger.PoolOrders(ctx)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for i := range orders {
		var err error
		switch o := orders[i]; {
		case o.State == alloc.PoolOrdering:
			err = p.resume(ctx, o)
		case o.State == alloc.PoolUncertain:
			err = p.findUncertain(ctx, o)
		case o.State == alloc.PoolPlaced && !o.ReleaseRequested.IsZero():
			err = p.seal(ctx, o)
		case o.State == alloc.PoolSealed:
			err = p.release(ctx, o)
		case o.State == alloc.PoolReleased:
			err = p.gone(ctx, o)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if orders, err = p.ledger.PoolOrders(ctx); err != nil {
		return errors.Join(append(errs, err)...)
	}
	demand, quiet, err := p.demand(ctx)
	if err != nil {
		// COULD-NOT-TELL IS NOT NO DEMAND, and it is not demand either: the floor is
		// still kept, and growth for demand waits for a reading, whatever the tiers that
		// could be read say.
		errs = append(errs, err)
		demand = nil
	}
	settling, serr := p.settling(ctx, orders)
	if serr != nil {
		// A JOIN NOT KNOWN TO BE SEEN might be counted twice, so growth for demand waits
		// for a reading as it does for demand's own.
		errs = append(errs, serr)
		demand = nil
	}
	ordered := map[config.Arch]bool{}
	for _, arch := range p.archs() {
		a := p.cfg.Archs[arch]
		c := count(orders, arch)
		if c.unknown > 0 {
			continue
		}
		// A HOST LEAVING IS BILLED UNTIL IT IS GONE, so it counts against the maximum,
		// and serves nothing, so it does not count towards the floor or demand. A host on
		// its way counts as serving: it was ordered for this.
		serving := c.active - c.leaving
		short := demand[arch]
		if c.active >= a.Max || (short == nil && serving >= a.Floor) {
			continue
		}
		// A HOST JOINED TOO RECENTLY FOR THE DEMAND READ TO HAVE SEEN IT is still coming
		// for the work it was ordered for, as one on its way is: its listener judges a
		// shortage again only at its next purchase, and until then the report counts the
		// work it will take.
		coming := slices.Concat(c.coming, settling[arch])
		plan := p.plan(a, orders, short, coming)
		// THE FLOOR COUNTS WHAT DEMAND ORDERS, and is ordered from the first choice not
		// passed over for what demand leaves of it.
		total := 0
		for _, o := range plan {
			total += o.n
		}
		first, ok := p.firstChoice(a, orders)
		if extra := a.Floor - serving - total; extra > 0 && ok {
			plan = append(plan, planned{first, extra})
		}
		if !ok && (short.any() || serving < a.Floor) {
			p.log.Warn("every choice for this architecture was refused recently; ordering nothing until the "+
				"backoff passes", "arch", arch, "backoff", p.cfg.RefusalBackoff)
		}
		budget := a.Max - c.active
		// ONE HOST FOR EACH PART BEFORE MORE FOR ANY, so a part a later choice serves is not
		// left behind a surge that fills the maximum.
		rounds := [2][]planned{}
		for _, o := range plan {
			rounds[0] = append(rounds[0], planned{o.choice, min(o.n, 1)})
			rounds[1] = append(rounds[1], planned{o.choice, o.n - min(o.n, 1)})
		}
	ordering:
		for _, round := range rounds {
			for _, o := range round {
				for n := min(o.n, budget); n > 0; n-- {
					// EVERY ORDER IS COMMITTED BEFORE IT IS SENT, and the next is sent only
					// once this one's source answered with its host: a refusal passes the
					// choice over at the next step, and an answer not known makes the next
					// step read it back before anything more is ordered on this architecture.
					ordered[arch] = true
					placed, err := p.order(ctx, arch, o.choice)
					if err != nil {
						errs = append(errs, err)
					}
					if err != nil || !placed {
						break ordering
					}
					budget--
				}
			}
		}
	}
	// SHRINKING READS DEMAND, so a reading it could not take shrinks nothing; nor does
	// it read an architecture this step ordered on from orders read before the step sent
	// them.
	for arch := range ordered {
		delete(quiet, arch)
	}
	if p.cfg.IdleAfter > 0 && err == nil {
		if serr := p.shrink(ctx, orders, quiet); serr != nil {
			errs = append(errs, serr)
		}
	}

	return errors.Join(errs...)
}

// shrink asks for the release of the joined host idle longest on each architecture whose
// serving hosts (a node joined and registered, no release asked for) outnumber its floor,
// with nothing unknown, nothing on its way and every tier's waiting work told, when it
// has held nothing for IdleAfter and none of that work is a shape a host of its own choice
// could place: work only another choice's host could place keeps it no more. A host a tier
// pins by name is never one: no host the pool orders could replace it. Nor is a host of a
// source that does not confirm gone, whose released order would hold a place under the
// maximum until a person closed it. One host per architecture per step: each release
// counts as leaving from the next step on, and the floor is read again then.
func (p *Pool) shrink(ctx context.Context, orders []alloc.PoolOrder, quiet map[config.Arch]*blockers) error {
	idle, err := p.ledger.PoolIdleHosts(ctx)
	if err != nil {
		return fmt.Errorf("pool: read the idle hosts: %w", err)
	}
	serving, err := p.ledger.PoolServingHosts(ctx)
	if err != nil {
		return fmt.Errorf("pool: count the serving hosts: %w", err)
	}
	pinned := map[string]bool{}
	for i := range p.cfg.Tiers {
		if n := p.cfg.Tiers[i].Node; n != "" {
			pinned[n] = true
		}
	}
	byID := map[string]*alloc.PoolOrder{}
	for i := range orders {
		byID[orders[i].ID] = &orders[i]
	}
	cutoff := p.now().Add(-p.cfg.IdleAfter)
	releasable := p.releasableBy(ctx)
	var errs []error
	for _, arch := range p.archs() {
		a := p.cfg.Archs[arch]
		c := count(orders, arch)
		if c.unknown > 0 || len(c.coming) > 0 || quiet[arch] == nil || quiet[arch].unknown ||
			serving[arch] <= a.Floor {
			continue
		}
		var pick *alloc.PoolIdleHost
		for i := range idle {
			h := &idle[i]
			if h.Arch != arch || h.Since.After(cutoff) || pinned[h.Node] || !releasable(byID[h.Order]) {
				continue
			}
			// A HOST NOTHING WAITING COULD USE IS IDLE FOR GOOD: work only another
			// choice's host could place keeps no host of this one.
			choice, known := Choice{}, false
			if o := byID[h.Order]; o != nil {
				if j := choiceOf(a.Choices, shapeOf(o)); j >= 0 {
					choice, known = a.Choices[j], true
				}
			}
			if quiet[arch].blocks(choice, known) {
				continue
			}
			if pick == nil || h.Since.Before(pick.Since) {
				pick = h
			}
		}
		if pick == nil {
			continue
		}
		reason := fmt.Sprintf("%s%s, past server.pool.idle_after %s", alloc.PoolShrinkReason,
			pick.Since.UTC().Format(time.RFC3339), p.cfg.IdleAfter)
		switch err := p.ledger.ReleaseIdlePoolHost(ctx, pick.Order, cutoff, a.Floor, reason); {
		case errors.Is(err, alloc.ErrPoolHostNotIdle):
			p.log.Info("a pool host the pool would release took work first; it stays", "order", pick.Order)
		case errors.Is(err, alloc.ErrPoolAtFloor):
			p.log.Info("a pool host the pool would release is needed for the floor now; it stays", "order", pick.Order)
		case err != nil:
			errs = append(errs, err)
		default:
			p.log.Info("releasing an idle pool host, by drain", "order", pick.Order, "arch", arch,
				"idle_since", pick.Since)
		}
	}

	return errors.Join(errs...)
}

// releasableBy answers whether an order's host could be taken back and its order closed
// with no person: its source is configured, answers gone for a host it took back (its
// terms for the order's shape), and orders where the order was placed now, because a
// release is sent only there and one refused elsewhere would hold the host, billed and
// serving nothing. Each source's scope is read once a step; an order, terms or a scope
// it cannot read is not releasable.
func (p *Pool) releasableBy(ctx context.Context) func(o *alloc.PoolOrder) bool {
	scopes := map[string]string{}
	unread := map[string]bool{}

	return func(o *alloc.PoolOrder) bool {
		if o == nil {
			return false
		}
		src := p.cfg.Sources[o.Source]
		if src == nil {
			return false
		}
		if terms, err := src.Terms(o.Shape); err != nil || !terms.ConfirmsGone {
			return false
		}
		if unread[o.Source] {
			return false
		}
		scope, ok := scopes[o.Source]
		if !ok {
			var err error
			if scope, err = src.Scope(ctx); err != nil {
				unread[o.Source] = true

				return false
			}
			scopes[o.Source] = scope
		}

		return scope == o.Scope
	}
}

// archs are the architectures the pool keeps, in one order every step, so the orders
// a step places, and the identifiers they are drawn under, do not depend on a map's.
func (p *Pool) archs() []config.Arch { return slices.Sorted(maps.Keys(p.cfg.Archs)) }

// IdleAfter is how long a joined host must have held nothing before the pool asks for
// its release, zero when the pool never shrinks itself.
func (p *Pool) IdleAfter() time.Duration { return p.cfg.IdleAfter }

// counts are an architecture's orders that hold or may hold a host (active), those
// whose outcome is not known (unknown), those placed, not yet joined and not held for a
// person (coming), and those whose host is being released (leaving), which are active
// until the source says they are gone.
type counts struct {
	active, unknown, leaving int
	// coming is each host on its way, by the source, shape and location it was ordered
	// as.
	coming []shape
}

// shape is the source, shape and location an order was placed as.
type shape struct{ source, shape, location string }

// shapeOf is the source, shape and location an order was placed as.
func shapeOf(o *alloc.PoolOrder) shape { return shape{o.Source, o.Shape, o.Location} }

// choiceOf is the index of the choice an order was placed as: its source, shape and
// location, since one source's shape in two locations is two choices; else, for an
// order whose location the config has since changed, the first of the same source and
// shape, which is the same size; else -1.
func choiceOf(choices []Choice, sh shape) int {
	if i := slices.IndexFunc(choices, func(c Choice) bool {
		return c.Source == sh.source && c.Shape == sh.shape && c.Location == sh.location
	}); i >= 0 {
		return i
	}

	return slices.IndexFunc(choices, func(c Choice) bool { return c.Source == sh.source && c.Shape == sh.shape })
}

// planned is a number of hosts of one choice a step orders.
type planned struct {
	choice Choice
	n      int
}

// part is the waiting work one choice is ordered for, and the hosts coming for it.
type part struct {
	choice Choice
	work   shortfall
	rooms  []room
	coming int
	// blind is a host coming for this work whose size billet does not know, which says
	// nothing of how much it will take.
	blind bool
}

// plan is the hosts of each choice the waiting work needs, in the order of the choices.
// Each tier's work goes to the first choice not passed over whose host could place it,
// so a tier only a later choice could place is ordered for beside one an earlier choice
// can. Each host coming fills its own choice's part first, never taking work another
// choice's hosts were ordered for before they could; its room left, and the room of
// hosts whose choice has no part now, then fill any part's work it can, in part order,
// and a part such room covers whole has something coming. A part whose need cannot be
// told (its choice unsized, a tier uncounted, a host coming for it of a size billet
// does not know) grows one host at a time while none is coming for it.
func (p *Pool) plan(a Policy, orders []alloc.PoolOrder, short *shortfall, coming []shape) []planned {
	if short == nil {
		return nil
	}
	rest := slices.Clone(short.work)
	var parts []*part
	for _, c := range a.Choices {
		if p.refusedRecently(c, orders) {
			continue
		}
		pt := &part{choice: c}
		rest = slices.DeleteFunc(rest, func(w waiting) bool {
			if !fits(c, w) {
				return false
			}
			if !w.counted || w.jobs > 0 {
				pt.work.work = append(pt.work.work, w)
			}

			return true
		})
		if len(pt.work.work) > 0 {
			parts = append(parts, pt)
		}
	}
	var spare []room
	for _, sh := range coming {
		i := choiceOf(a.Choices, sh)
		if i < 0 {
			// A SHAPE NO CHOICE NAMES NOW could be serving any of it.
			for _, pt := range parts {
				pt.coming, pt.blind = pt.coming+1, true
			}

			continue
		}
		ch := a.Choices[i]
		j := slices.IndexFunc(parts, func(pt *part) bool { return pt.choice == ch })
		sized := ch.VCPU > 0 && ch.Memory > 0
		switch {
		case j >= 0 && sized:
			parts[j].coming++
			parts[j].rooms = append(parts[j].rooms, room{ch.VCPU, ch.Memory})
		case j >= 0:
			parts[j].coming, parts[j].blind = parts[j].coming+1, true
		case sized:
			// ITS CHOICE HAS NO PART NOW (refused, or its work gone to another): its room
			// goes to whichever part's work it can take, below.
			spare = append(spare, room{ch.VCPU, ch.Memory})
		default:
			// AN UNSIZED HOST WHOSE CHOICE HAS NO PART says nothing of what it takes, so
			// the first part it could serve waits for it.
			if k := slices.IndexFunc(parts, func(pt *part) bool {
				return slices.ContainsFunc(pt.work.work, func(w waiting) bool { return fits(ch, w) })
			}); k >= 0 {
				parts[k].coming, parts[k].blind = parts[k].coming+1, true
			}
		}
	}
	// EACH HOST TAKES FROM ITS OWN CHOICE'S PART FIRST, never work another choice's hosts
	// were ordered for, and then its room left takes from whichever part's work it can,
	// in the order of the parts, with the room of hosts whose choice has none: a host
	// coming is never ordered for twice, nor its room left unused.
	for _, pt := range parts {
		pt.work = shortfall{work: slices.Clone(pt.work.work)}
		pt.work.fill(pt.rooms)
		spare = append(spare, pt.rooms...)
	}
	for _, pt := range parts {
		// A BLIND PART ORDERS NOTHING while its host is coming, so it takes no room
		// another part could use; and room that covers only part of a part's work is no
		// reason to hold its growth.
		if !pt.blind && pt.work.fill(spare) && !pt.work.any() {
			pt.coming++
		}
	}
	var out []planned
	for _, pt := range parts {
		need, sized := 0, false
		if !pt.blind {
			need, sized = pt.work.hosts(pt.choice)
		}
		switch {
		case sized && need > 0:
			out = append(out, planned{pt.choice, need})
		case !sized && pt.coming == 0:
			out = append(out, planned{pt.choice, 1})
		}
	}

	return out
}

func count(orders []alloc.PoolOrder, arch config.Arch) counts {
	var c counts
	for i := range orders {
		o := &orders[i]
		if o.Arch != arch {
			continue
		}
		switch o.State {
		case alloc.PoolOrdering, alloc.PoolUncertain:
			c.active++
			c.unknown++
		case alloc.PoolPlaced:
			c.active++
			switch {
			case !o.ReleaseRequested.IsZero():
				c.leaving++
			case o.NodeName == "" && o.JoinHold == "":
				// A HELD ORDER IS NOT ON ITS WAY: its host joins only once a person acts,
				// and counting it would stop growth for demand until then.
				c.coming = append(c.coming, shapeOf(o))
			}
		case alloc.PoolSealed, alloc.PoolReleased:
			c.active++
			c.leaving++
		}
	}

	return c
}

// shortfall is the work an architecture's Firecracker tiers have waiting that only
// hosts stand in the way of: each short tier's unstarted jobs at its shape, or uncounted
// when a short tier's count is not in hand.
type shortfall struct {
	work []waiting
}

// waiting is one short tier's unstarted jobs and its shape, and whether its count is in
// hand: an uncounted tier's shape still says which hosts could serve it.
type waiting struct {
	jobs, vcpu int
	memory     config.ByteSize
	counted    bool
}

// any reports whether anything is waiting: a tier uncounted, or one with jobs left.
func (s *shortfall) any() bool {
	return s != nil && slices.ContainsFunc(s.work, func(w waiting) bool { return !w.counted || w.jobs > 0 })
}

// uncounted reports whether any short tier's count is not in hand, which says nothing of
// how many hosts the whole needs.
func (s *shortfall) uncounted() bool {
	return slices.ContainsFunc(s.work, func(w waiting) bool { return !w.counted })
}

// fits reports whether a host of a choice could ever place a shape: within its offer
// where that is measured, within the type's own size where only that is known, and yes
// where billet knows neither, since it cannot tell.
func fits(c Choice, w waiting) bool {
	switch {
	case c.VCPU > 0 && c.Memory > 0:
		return w.vcpu <= c.VCPU && w.memory <= c.Memory
	case c.WholeVCPU > 0 && c.WholeMemory > 0:
		return w.vcpu <= c.WholeVCPU && w.memory <= c.WholeMemory
	default:
		return true
	}
}

// hosts is how many hosts of a choice the waiting work needs, each tier packed on hosts
// of its own as placement would fill them, and whether that can be told: a count not in
// hand, a size billet has not measured, or a shape a host cannot hold says nothing about
// how many, and the pool then grows one host at a time.
func (s *shortfall) hosts(c Choice) (int, bool) {
	if s.uncounted() || c.VCPU <= 0 || c.Memory <= 0 {
		return 0, false
	}
	n := 0
	for _, w := range s.work {
		if w.vcpu <= 0 || w.memory <= 0 {
			return 0, false
		}
		per := min(c.VCPU/w.vcpu, int(c.Memory/w.memory))
		if per <= 0 {
			return 0, false
		}
		n += (w.jobs + per - 1) / per
	}

	return n, true
}

// room is what a host coming still offers its guests.
type room struct {
	vcpu   int
	memory config.ByteSize
}

// fill takes from the counted work what the rooms hold, filling each room tier by tier as
// placement would, and leaves in each room what it did not take. It reports whether any
// room took anything.
func (s *shortfall) fill(rooms []room) bool {
	took := false
	for r := range rooms {
		for i := range s.work {
			w := &s.work[i]
			if !w.counted || w.vcpu <= 0 || w.memory <= 0 {
				continue
			}
			take := min(w.jobs, rooms[r].vcpu/w.vcpu, int(rooms[r].memory/w.memory))
			w.jobs -= take
			rooms[r].vcpu -= take * w.vcpu
			rooms[r].memory -= config.ByteSize(take) * w.memory
			took = took || take > 0
		}
	}

	return took
}

// ceiling bounds the waiting work to what the deployment's ceiling could ever buy, each
// tier in turn: hosts past it would join and hold nothing.
func (s *shortfall) ceiling(vcpu int, memory config.ByteSize) {
	if vcpu <= 0 || memory <= 0 {
		return
	}
	for i := range s.work {
		w := &s.work[i]
		if w.vcpu <= 0 || w.memory <= 0 {
			continue
		}
		w.jobs = max(min(w.jobs, vcpu/w.vcpu, int(memory/w.memory)), 0)
		vcpu -= w.jobs * w.vcpu
		memory -= config.ByteSize(w.jobs) * w.memory
	}
}

// demand is the architectures a Firecracker tier is short of hosts on (work it could
// not buy for, and only hosts to blame), with that work, and the architectures known to
// have no demand at all (quiet): every Firecracker tier there counted its unstarted
// work and found none, is short of nothing, and had its poll answered by GitHub
// recently enough to say so. A report a listener writes with its count unknown (a
// session recovered, a launch ended) says no shortage and is not quiet, because no
// shortage is not no demand; nor is one republished from a poll GitHub has not answered
// for longer than the freshness, whose own date is new and whose count is old. A tier
// naming no architecture may be placed on any host, so every architecture's quiet
// answers to it too, though it is no architecture's demand to grow for. Both are read
// from reports fresh enough to say so. A Firecracker tier with an architecture whose
// report is missing, stale or in error makes the whole reading unknown.
func (p *Pool) demand(ctx context.Context) (map[config.Arch]*shortfall, map[config.Arch]*blockers, error) {
	reports, err := p.ledger.CapacityReports(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrDemandUnknown, err)
	}
	out := map[config.Arch]*shortfall{}
	quiet := map[config.Arch]*blockers{}
	for arch := range p.cfg.Archs {
		quiet[arch] = &blockers{}
	}
	waitOn := func(t *config.Tier, unknown bool) {
		for arch, b := range quiet {
			switch {
			case t.Arch != "" && t.Arch != arch:
			case unknown:
				b.unknown = true
			default:
				b.shapes = append(b.shapes, waiting{vcpu: t.VCPU, memory: t.Memory})
			}
		}
	}
	var unknown []string
	for i := range p.cfg.Tiers {
		t := &p.cfg.Tiers[i]
		// A TIER PINNED TO ONE NODE IS NO POOL'S DEMAND: no host the pool orders is that
		// node, so growing for it would order hosts its work can never run on, up to the
		// maximum, while it waits as before.
		if !servesFirecracker(t) || t.Node != "" {
			continue
		}
		// NOR IS A TIER CONFINED TO ANOTHER SITE: the pool's hosts join at its own, and
		// would place none of its work.
		if t.Site != "" && t.Site != p.cfg.Site {
			continue
		}
		// NOR IS A TIER NO CHOICE'S HOST COULD EVER PLACE (one wider than every pool
		// host, which the deployment's own hosts run): it neither grows the pool nor
		// keeps it from shrinking, nor spends the ceiling a tier it could serve needs.
		if !p.placeable(t) {
			continue
		}
		r, ok := reports[t.Label]
		observed, parseErr := time.Parse(time.RFC3339Nano, r.ObservedAt)
		if !ok || r.ObservationError != "" || parseErr != nil || p.now().Sub(observed) > p.cfg.DemandFreshness {
			if t.Arch == "" {
				waitOn(t, true)
			} else {
				unknown = append(unknown, t.Label)
			}

			continue
		}
		if r.Listener.HostShortage && t.Arch != "" {
			if u := r.Listener.Unstarted; u == nil {
				s := shortOf(out, t.Arch)
				s.work = append(s.work, waiting{vcpu: t.VCPU, memory: t.Memory})
			} else if n := buyable(t, r, *u); n > 0 {
				s := shortOf(out, t.Arch)
				s.work = append(s.work, waiting{jobs: n, vcpu: t.VCPU, memory: t.Memory, counted: true})
			}
		}
		answered, answerErr := time.Parse(time.RFC3339Nano, r.Listener.AnsweredAt)
		switch u := r.Listener.Unstarted; {
		case u == nil || answerErr != nil || p.now().Sub(answered) > p.cfg.DemandFreshness:
			waitOn(t, true)
		case *u != 0 || r.Listener.HostShortage:
			waitOn(t, false)
		}
	}
	for _, s := range out {
		s.ceiling(p.cfg.CeilingVCPU, p.cfg.CeilingMemory)
	}
	if len(unknown) > 0 {
		return out, nil, fmt.Errorf("%w: no fresh report for %v", ErrDemandUnknown, unknown)
	}

	return out, quiet, nil
}

// blockers is what keeps an architecture's idle hosts from being released: the shapes
// of the work waiting there, and whether any tier's could not be told.
type blockers struct {
	unknown bool
	shapes  []waiting
}

// blocks reports whether the work waiting could hold a host of a choice: any work a host
// of it could place, any work at all where its choice is not known, or anything that
// could not be told.
func (b *blockers) blocks(c Choice, known bool) bool {
	if b == nil || b.unknown {
		return true
	}

	return slices.ContainsFunc(b.shapes, func(w waiting) bool { return !known || fits(c, w) })
}

// placeable reports whether a host of any choice the pool orders could place a tier's
// shape, on its architecture, or on any where it names none.
func (p *Pool) placeable(t *config.Tier) bool {
	for arch, a := range p.cfg.Archs {
		if t.Arch != "" && t.Arch != arch {
			continue
		}
		if slices.ContainsFunc(a.Choices, func(c Choice) bool { return fits(c, waiting{vcpu: t.VCPU, memory: t.Memory}) }) {
			return true
		}
	}

	return false
}

// shortOf is an architecture's shortfall, made on first use.
func shortOf(out map[config.Arch]*shortfall, arch config.Arch) *shortfall {
	s := out[arch]
	if s == nil {
		s = &shortfall{}
		out[arch] = s
	}

	return s
}

// buyable is how much of a tier's unstarted work more hosts could ever buy for: what its
// max_concurrent leaves beside what it holds. A host shortage says only that hosts bind
// now; the tier's cap binds the next purchase but one, and hosts ordered past it would
// join and hold nothing.
func buyable(t *config.Tier, r alloc.TierCapacity, unstarted int) int {
	if t.MaxConcurrent <= 0 {
		return unstarted
	}
	held := r.Discovery + r.Pending + r.Launching + r.Idle + r.Running + r.Cleanup + r.Unknown

	return max(min(unstarted, t.MaxConcurrent-held), 0)
}

// settling counts, for each architecture, the joined hosts that have held nothing since
// their node was admitted, within the demand's freshness of it: a listener judges a
// shortage again only at its next purchase, so until then its report still counts the
// work such a host will take, and a step that read the host as serving would order for
// that work again.
func (p *Pool) settling(ctx context.Context, orders []alloc.PoolOrder) (map[config.Arch][]shape, error) {
	idle, err := p.ledger.PoolIdleHosts(ctx)
	if err != nil {
		return nil, fmt.Errorf("pool: read the hosts joined: %w", err)
	}
	byID := map[string]*alloc.PoolOrder{}
	for i := range orders {
		byID[orders[i].ID] = &orders[i]
	}
	out := map[config.Arch][]shape{}
	for _, h := range idle {
		o := byID[h.Order]
		if o == nil || h.Joined.IsZero() || !h.Since.Equal(h.Joined) || p.now().Sub(h.Joined) >= p.cfg.DemandFreshness {
			continue
		}
		out[h.Arch] = append(out[h.Arch], shapeOf(o))
	}

	return out, nil
}

func servesFirecracker(t *config.Tier) bool {
	if t.Provider == config.ProviderFirecracker {
		return true
	}
	for _, k := range t.Providers {
		if k == config.ProviderFirecracker {
			return true
		}
	}

	return false
}

// order places one order for an architecture from a choice, and answers whether its
// source placed a host for it.
func (p *Pool) order(ctx context.Context, arch config.Arch, choice Choice) (bool, error) {
	scope, err := p.cfg.Sources[choice.Source].Scope(ctx)
	if err != nil {
		return false, fmt.Errorf("pool: where %s orders: %w", choice.Source, err)
	}
	id, err := p.newID()
	if err != nil {
		return false, err
	}
	o := alloc.PoolOrder{
		ID: id, Source: choice.Source, Scope: scope,
		Shape: choice.Shape, Location: choice.Location, Arch: arch,
	}
	if err := p.ledger.RecordPoolOrder(ctx, o); err != nil {
		return false, err
	}
	p.log.Info("ordering a pool host", "order", id, "arch", arch, "source", choice.Source, "shape", choice.Shape)

	return p.send(ctx, o, true)
}

// firstChoice is the first choice its source has not refused inside the backoff.
func (p *Pool) firstChoice(a Policy, orders []alloc.PoolOrder) (Choice, bool) {
	for _, c := range a.Choices {
		if !p.refusedRecently(c, orders) {
			return c, true
		}
	}

	return Choice{}, false
}

// refusedRecently reports whether a choice's source refused it inside the backoff.
func (p *Pool) refusedRecently(c Choice, orders []alloc.PoolOrder) bool {
	for i := range orders {
		o := &orders[i]
		if o.State == alloc.PoolRefused && o.Source == c.Source && o.Shape == c.Shape &&
			o.Location == c.Location && p.now().Sub(o.Updated) < p.cfg.RefusalBackoff {
			return true
		}
	}

	return false
}

// send asks the source for an order already committed, with a fresh join token, and
// records the answer. On the first attempt, a refusal, or a failure before anything
// was sent, is the order's answer. On a resend it is not: it says nothing about the
// first attempt, which may have placed a host, so the order is uncertain. Any other
// answer leaves the order being ordered, for the next step to read back. It answers
// whether the source placed a host and the ledger recorded it.
func (p *Pool) send(ctx context.Context, o alloc.PoolOrder, first bool) (bool, error) {
	notSent := func(err error) error {
		if !first {
			return err
		}
		if rerr := p.ledger.PoolOrderRefused(ctx, o.ID, "not sent: "+err.Error()); rerr != nil {
			return errors.Join(err, rerr)
		}

		return err
	}
	token, err := p.ledger.NewPoolJoinToken(ctx, o.ID, p.cfg.TokenLife)
	if err != nil {
		return false, notSent(fmt.Errorf("pool: mint the join token of order %s: %w", o.ID, err))
	}
	boot, err := p.cfg.Boot(o.ID, token)
	if err != nil {
		return false, notSent(fmt.Errorf("pool: render the boot of order %s: %w", o.ID, err))
	}
	host, err := p.cfg.Sources[o.Source].Order(ctx, hostsource.Request{
		Order: o.ID, Shape: o.Shape, Location: o.Location, Arch: o.Arch, Boot: hostsource.NewSecret(boot),
	})
	switch {
	case err == nil:
		if err := p.ledger.PoolOrderPlaced(ctx, o.ID, host.ID); err != nil {
			return false, err
		}

		return true, nil
	case errors.Is(err, hostsource.ErrNoStock), errors.Is(err, hostsource.ErrQuota), errors.Is(err, hostsource.ErrRefused),
		errors.Is(err, hostsource.ErrNotSent):
		if !first {
			p.log.Warn("a resend was refused, and the first attempt may have placed a host; the order is uncertain",
				"order", o.ID, "err", err)

			return false, p.ledger.PoolOrderUncertain(ctx, o.ID,
				"a resend was refused, and the first attempt may have placed a host: "+err.Error())
		}
		p.log.Warn("the source refused a pool order", "order", o.ID, "source", o.Source, "err", err)

		return false, p.ledger.PoolOrderRefused(ctx, o.ID, err.Error())
	}
	p.log.Warn("a pool order's answer is not known; the next step reads it back", "order", o.ID, "err", err)

	return false, nil
}

// resume reads an order back where it was placed. Found, it is placed. Listed as
// absent, it is sent again only inside the source's deduplication window from its
// first attempt; past it, it is uncertain. A failed read, or a source whose scope has
// changed since the order, decides nothing.
func (p *Pool) resume(ctx context.Context, o alloc.PoolOrder) error {
	src := p.cfg.Sources[o.Source]
	if src == nil {
		return p.ledger.PoolOrderUncertain(ctx, o.ID, fmt.Sprintf(
			"its source %s is no longer configured, so it cannot be read back", o.Source))
	}
	scope, err := src.Scope(ctx)
	if err != nil {
		return fmt.Errorf("pool: where order %s's source orders now: %w", o.ID, err)
	}
	if scope != o.Scope {
		// UNCERTAIN, NOT WAITING: a read anywhere else could miss the host it placed,
		// and a person can look where it was placed and close it.
		return p.ledger.PoolOrderUncertain(ctx, o.ID, fmt.Sprintf(
			"it was placed in %s and its source now orders in %s, so it cannot be read back", o.Scope, scope))
	}
	host, found, err := src.Find(ctx, o.ID)
	if err != nil {
		return fmt.Errorf("pool: read back order %s: %w", o.ID, err)
	}
	if found {
		return p.ledger.PoolOrderPlaced(ctx, o.ID, host.ID)
	}
	terms, err := src.Terms(o.Shape)
	if err != nil {
		// A SHAPE ITS SOURCE NO LONGER DECLARES CANNOT BE SENT AGAIN, so the order is
		// uncertain, still read back where it was placed, rather than ordering for good
		// and holding its architecture with it.
		return p.ledger.PoolOrderUncertain(ctx, o.ID, fmt.Sprintf(
			"%s lists no host for this order, and its shape %s cannot be sent again: %v", o.Source, o.Shape, err))
	}
	if terms.IdempotentFor > 0 && p.now().Sub(o.FirstAttempt) < terms.IdempotentFor {
		_, err := p.send(ctx, o, false)

		return err
	}

	return p.ledger.PoolOrderUncertain(ctx, o.ID, fmt.Sprintf(
		"%s lists no host for this order, and a resend %v after the first attempt could place a second one",
		o.Source, p.now().Sub(o.FirstAttempt).Round(time.Second)))
}

// findUncertain reads an uncertain order back where it was placed, and only there:
// a host its source now lists is the order's, placed and never sent again, so the
// host whose answer was lost can join. Anywhere else, with its source gone, or listed
// as absent, the order waits for a person as before.
func (p *Pool) findUncertain(ctx context.Context, o alloc.PoolOrder) error {
	src := p.cfg.Sources[o.Source]
	if src == nil {
		return nil
	}
	scope, err := src.Scope(ctx)
	if err != nil {
		return fmt.Errorf("pool: where uncertain order %s's source orders now: %w", o.ID, err)
	}
	if scope != o.Scope {
		return nil
	}
	host, found, err := src.Find(ctx, o.ID)
	if err != nil {
		return fmt.Errorf("pool: read back uncertain order %s: %w", o.ID, err)
	}
	if !found {
		return nil
	}
	p.log.Info("an uncertain pool order's host is listed where it was placed; the order is placed",
		"order", o.ID, "host", host.ID)

	return p.ledger.UncertainPoolOrderFound(ctx, o.ID, host.ID)
}

// seal seals a joined host whose release was asked for once the ledger proves it holds
// nothing, then asks its source to take it back. A host still draining waits for the
// next step; that is not an error.
func (p *Pool) seal(ctx context.Context, o alloc.PoolOrder) error {
	if _, err := p.ledger.SealPoolRelease(ctx, o.ID); errors.Is(err, alloc.ErrPoolReleaseWaits) {
		p.log.Info("a pool host's release waits for it to drain", "order", o.ID, "why", err)

		return nil
	} else if err != nil {
		return fmt.Errorf("pool: seal the release of order %s: %w", o.ID, err)
	}
	p.log.Info("a pool host is sealed for release: its certificates are revoked", "order", o.ID, "host", o.HostID)

	return p.release(ctx, o)
}

// release asks the source to take back a sealed order's host only where its order was
// placed: a source whose scope has changed since is not where the host is, and a person
// releases it by hand.
//
// THE PROOF IS READ LAST, after the source's scope, which is a round trip of its own
// (STS, on AWS): a contradiction committed while that was answered refuses the release,
// where a proof read before it would have been sent regardless. The seal's own proof is
// not carried here for the same reason.
func (p *Pool) release(ctx context.Context, o alloc.PoolOrder) error {
	src := p.cfg.Sources[o.Source]
	if src == nil {
		return fmt.Errorf("pool: order %s is sealed, and its source %s is no longer configured to release it", o.ID,
			o.Source)
	}
	scope, err := src.Scope(ctx)
	if err != nil {
		return fmt.Errorf("pool: where sealed order %s's source orders now: %w", o.ID, err)
	}
	if scope != o.Scope {
		return fmt.Errorf("pool: order %s is sealed in %s and its source now orders in %s, so it is released by hand",
			o.ID, o.Scope, scope)
	}
	proof, err := p.ledger.PoolReleaseProof(ctx, o.ID)
	if err != nil {
		return fmt.Errorf("pool: the release proof of order %s: %w", o.ID, err)
	}
	if err := src.Release(ctx, proof); err != nil {
		return fmt.Errorf("pool: release order %s's host %s: %w", o.ID, o.HostID, err)
	}
	p.log.Info("a pool host was released", "order", o.ID, "host", o.HostID)

	return p.ledger.PoolOrderReleased(ctx, o.ID)
}

// gone asks the source whether a released host is gone. Only its own terminal answer
// closes the order; not-found or a failed read waits.
func (p *Pool) gone(ctx context.Context, o alloc.PoolOrder) error {
	src := p.cfg.Sources[o.Source]
	if src == nil {
		return fmt.Errorf("pool: order %s is released, and its source %s is no longer configured to say it is gone; "+
			"a person closes it (`billet pool close`)", o.ID, o.Source)
	}
	// ONLY WHERE IT WAS PLACED: a source ordering somewhere else would be asked about
	// a host id it never had, and its answer is about nothing of this order's.
	scope, err := src.Scope(ctx)
	if err != nil {
		return fmt.Errorf("pool: where released order %s's source orders now: %w", o.ID, err)
	}
	if scope != o.Scope {
		return fmt.Errorf("pool: order %s was released in %s and its source now orders in %s; a person closes it "+
			"(`billet pool close`)", o.ID, o.Scope, scope)
	}
	presence, err := src.Gone(ctx, o.HostID)
	if err != nil {
		return fmt.Errorf("pool: whether order %s's host %s is gone: %w", o.ID, o.HostID, err)
	}
	if presence != hostsource.PresenceGone {
		return nil
	}
	p.log.Info("a released pool host is gone", "order", o.ID, "host", o.HostID)

	return p.ledger.PoolOrderGone(ctx, o.ID)
}

func newOrderID() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("pool: draw an order id: %w", err)
	}

	return "p" + hex.EncodeToString(b), nil
}
