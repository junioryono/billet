package pool

import (
	"bytes"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/hostsource"
)

// sizedChoice is a choice whose host offers 16 vCPU and 64 GiB, so four 4-vCPU jobs.
func sizedChoice() Choice {
	return Choice{Source: "first", Shape: "z1d.metal", VCPU: 16, Memory: 64 * config.GiB}
}

// shapedTier is a Firecracker tier of 4 vCPU and 16 GiB.
func shapedTier(label string) config.Tier {
	t := firecrackerTier(label)
	t.VCPU, t.Memory = 4, 16*config.GiB

	return t
}

// reportShort sets a tier's report as its listener writes it: short of hosts, with this
// many jobs GitHub assigned it beyond its runners, or a count not in hand (nil).
func (r *rig) reportShort(label string, unstarted *int) {
	r.ledger.mu.Lock()
	defer r.ledger.mu.Unlock()
	r.ledger.reports[label] = alloc.TierCapacity{
		ObservedAt: r.now.UTC().Format(time.RFC3339Nano),
		Listener:   alloc.ListenerCapacity{HostShortage: true, Unstarted: unstarted},
	}
}

func jobs(n int) *int { return &n }

// A SURGE IS ORDERED AT ONCE, as many hosts as the work waiting needs, within the
// maximum (#1030): sixty 4-vCPU jobs need fifteen hosts of four each, and one host at a
// time with a lead time each was a queue of hours.
func TestASurgeOrdersTheHostsItsWaitingWorkNeedsWithinTheMaximum(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ max, jobs, want int }{
		"capped by the maximum": {10, 60, 10},
		"what the work needs":   {20, 60, 15},
		"a part host rounds up": {20, 13, 4},
		"one job is one host":   {20, 1, 1},
		"nothing waiting":       {20, 0, 0},
	} {
		r := newRig(t, Policy{Max: c.max, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
		r.reportShort("t", jobs(c.jobs))
		step(t, r)
		if got := len(r.first.requests()); got != c.want {
			t.Errorf("%s: ordered %d hosts, want %d", name, got, c.want)
		}
	}
}

// HOSTS ON THEIR WAY ARE COUNTED: they were ordered for the same work, so a step orders
// only what more the work needs, and nothing while those on their way already cover it.
func TestASurgeCountsTheHostsOnTheirWay(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.reportShort("t", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("eight jobs ordered %d hosts, want 2", got)
	}
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("the same eight jobs, two hosts on their way: %d ordered in all, want 2", got)
	}
	r.reportShort("t", jobs(20))
	step(t, r)
	if got := len(r.first.requests()); got != 5 {
		t.Fatalf("twenty jobs, two hosts on their way: %d ordered in all, want 5", got)
	}
}

// ONE HOST AT A TIME WHEN THE NEED CANNOT BE TOLD: a size billet never measured, or
// work whose count is not in hand, orders one host and nothing more while it is on its way.
func TestAnUnsizedShortageGrowsOneHostAtATime(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		choice    Choice
		unstarted *int
	}{
		"a size never measured": {Choice{Source: "first", Shape: "z1d.metal"}, jobs(60)},
		"a count not in hand":   {sizedChoice(), nil},
	} {
		r := newRig(t, Policy{Max: 20, Choices: []Choice{c.choice}}, shapedTier("t"))
		r.reportShort("t", c.unstarted)
		step(t, r)
		step(t, r)
		if got := len(r.first.requests()); got != 1 {
			t.Errorf("%s: ordered %d hosts over two steps, want 1", name, got)
		}
	}
	// ONE TIER UNCOUNTED BESIDE ONE COUNTED says nothing of the whole: what the counted
	// one needs is not what the architecture needs, so the pool grows one at a time.
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("counted"), shapedTier("uncounted"))
	r.reportShort("counted", jobs(40))
	r.reportShort("uncounted", nil)
	step(t, r)
	if got := len(r.first.requests()); got != 1 {
		t.Errorf("a counted tier beside an uncounted one: ordered %d hosts, want 1", got)
	}
}

// AN ANSWER NOT KNOWN STOPS THE SURGE: the next order is not sent, and nothing more is
// ordered on the architecture until the next step has read that one back, since it may
// hold a host the need already counts.
func TestASurgeStopsAtAnAnswerNotKnown(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.first.answer = func(req hostsource.Request) (hostsource.Host, error) {
		if req.Order == "o-2" {
			return hostsource.Host{}, errors.New("the connection was reset")
		}

		return hostsource.Host{ID: "host-" + req.Order}, nil
	}
	r.reportShort("t", jobs(60))
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("sent %d orders, want 2: the second's answer is not known", got)
	}
	if got := r.ledger.states()["o-2"]; got != alloc.PoolOrdering {
		t.Fatalf("o-2 is %s, want still ordering", got)
	}
	// THE NEXT STEP READS o-2 BACK, AND SENDS IT AGAIN inside its deduplication window,
	// which is the same order: no new one is placed while it is unknown.
	step(t, r)
	orders := map[string]bool{}
	for _, req := range r.first.requests() {
		orders[req.Order] = true
	}
	if len(orders) != 2 {
		t.Fatalf("a step with an order unknown asked for %v, want o-1 and o-2 alone", orders)
	}
}

// A REFUSAL STOPS THE SURGE AT ITS CHOICE: the step orders nothing more from it, and the
// next step passes it over for the next choice, as a single order's refusal does.
func TestASurgeStopsAtARefusal(t *testing.T) {
	t.Parallel()
	second := Choice{Source: "second", Shape: "s2.c2.small", Location: "PHX", VCPU: 16, Memory: 64 * config.GiB}
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice(), second}}, shapedTier("t"))
	r.first.answer = func(req hostsource.Request) (hostsource.Host, error) {
		if req.Order == "o-3" {
			return hostsource.Host{}, hostsource.ErrNoStock
		}

		return hostsource.Host{ID: "host-" + req.Order}, nil
	}
	r.reportShort("t", jobs(60))
	step(t, r)
	if got := len(r.first.requests()); got != 3 {
		t.Fatalf("sent %d orders, want 3: the third was refused", got)
	}
	if got := len(r.second.requests()); got != 0 {
		t.Fatalf("the step went on to the next choice: %d orders", got)
	}
	step(t, r)
	if got := len(r.second.requests()); got != 13 {
		t.Fatalf("the next step ordered %d from the next choice, want 13 (fifteen needed, two placed)", got)
	}
}

// joinPlaced marks a placed order joined at the rig's now: its node admitted, and holding
// nothing since.
func (r *rig) joinPlaced(id string) {
	r.ledger.mu.Lock()
	defer r.ledger.mu.Unlock()
	for i := range r.ledger.orders {
		if o := &r.ledger.orders[i]; o.ID == id {
			o.NodeName = alloc.PoolNodeName(id)
		}
	}
	if r.ledger.idleSince == nil {
		r.ledger.idleSince, r.ledger.joinedAt = map[string]time.Time{}, map[string]time.Time{}
	}
	r.ledger.idleSince[id], r.ledger.joinedAt[id] = r.now, r.now
}

// A SURGE'S HOSTS JOINING ORDER NOTHING MORE until the demand read has seen them (#1030):
// a listener judges its shortage again only at its next purchase, so the report a step
// reads just after a join still counts the work the joined hosts will take. Past the
// demand's freshness, a host that still holds nothing is one the work did not take, and
// the pool grows again.
func TestASurgesHostsJoiningOrderNothingMoreUntilTheDemandHasSeenThem(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.reportShort("t", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("eight jobs ordered %d hosts, want 2", got)
	}
	r.joinPlaced("o-1")
	r.joinPlaced("o-2")
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("two hosts just joined, the report unchanged: %d ordered in all, want 2", got)
	}
	r.now = r.now.Add(DefaultDemandFreshness)
	r.reportShort("t", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 4 {
		t.Fatalf("the work still waiting a freshness after they joined idle: %d ordered in all, want 4", got)
	}
}

// A JOINED HOST THAT TOOK WORK IS SERVING, not coming: the work waiting is what it could
// not take, and the hosts it needs are ordered beside it.
func TestAJoinedHostThatTookWorkIsBesideTheSurge(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.joined("o-busy", "i-busy", false)
	r.reportShort("t", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("a busy host and eight jobs waiting: ordered %d, want 2", got)
	}
	// AND THE FLOOR STILL HOLDS when the work needs less than it.
	r = newRig(t, Policy{Floor: 5, Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.reportShort("t", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 5 {
		t.Fatalf("a floor of five beside work needing two: ordered %d, want 5", got)
	}
}

// THE WORK IS PACKED BY WHICHEVER OF ITS SHAPE BINDS, and each tier's on hosts of its
// own: a tier of 2 vCPU and 32 GiB fits twice on a 16-vCPU, 64-GiB host, not eight
// times, and two tiers' work is summed.
func TestASurgePacksEachTiersShapeByWhatBinds(t *testing.T) {
	t.Parallel()
	wide := firecrackerTier("wide")
	wide.VCPU, wide.Memory = 2, 32*config.GiB
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, wide)
	r.reportShort("wide", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 4 {
		t.Fatalf("eight jobs of 2 vCPU and 32 GiB: ordered %d hosts, want 4", got)
	}
	r = newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("a"), shapedTier("b"))
	r.reportShort("a", jobs(8))
	r.reportShort("b", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 4 {
		t.Fatalf("two tiers of eight jobs each: ordered %d hosts, want 4", got)
	}
}

// A SURGE IS SIZED ONLY FOR WORK MORE HOSTS COULD EVER BUY: a host shortage says only that
// hosts bind now, and a tier's max_concurrent, or the deployment's ceiling, binds what
// comes after it.
func TestASurgeIsSizedOnlyForWorkMoreHostsCouldBuy(t *testing.T) {
	t.Parallel()
	capped := shapedTier("t")
	capped.MaxConcurrent = 10
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, capped)
	r.ledger.reports["t"] = alloc.TierCapacity{
		ObservedAt: r.now.UTC().Format(time.RFC3339Nano), Running: 2,
		Listener: alloc.ListenerCapacity{HostShortage: true, Unstarted: jobs(60)},
	}
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("sixty waiting, a cap of ten with two running: ordered %d hosts, want 2 (eight jobs)", got)
	}
	r = newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.pool.cfg.CeilingVCPU, r.pool.cfg.CeilingMemory = 20, 1024*config.GiB
	r.reportShort("t", jobs(60))
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("sixty waiting under a ceiling of 20 vCPU: ordered %d hosts, want 2 (five jobs)", got)
	}
}

// A TIER CONFINED TO ANOTHER SITE IS NO DEMAND OF THE POOL'S: its hosts join at their
// own, and would place none of it. One confined to the pool's site is.
func TestATierAtAnotherSiteIsNoDemandOfThePools(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		site string
		want int
	}{
		"another site":    {"home", 0},
		"the pool's site": {"aws-a", 2},
		"no site at all":  {"", 2},
	} {
		tier := shapedTier("t")
		tier.Site = c.site
		r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, tier)
		r.pool.cfg.Site = "aws-a"
		r.reportShort("t", jobs(8))
		step(t, r)
		if got := len(r.first.requests()); got != c.want {
			t.Errorf("%s: ordered %d hosts, want %d", name, got, c.want)
		}
	}
}

// A CHOICE WHOSE HOST CANNOT HOLD THE WORK IS PASSED OVER, since it would join and place
// nothing; and with none that can, the floor is kept and nothing is ordered for it.
func TestAChoiceThatCannotHoldTheWorkIsPassedOver(t *testing.T) {
	t.Parallel()
	small := Choice{Source: "first", Shape: "m8id.xlarge", VCPU: 3, Memory: 10 * config.GiB}
	big := Choice{Source: "second", Shape: "s2.c2.small", Location: "PHX", VCPU: 16, Memory: 64 * config.GiB}
	r := newRig(t, Policy{Max: 20, Choices: []Choice{small, big}}, shapedTier("t"))
	r.reportShort("t", jobs(8))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 0 || second != 2 {
		t.Fatalf("a 4-vCPU tier: ordered %d of the 3-vCPU choice and %d of the 16, want 0 and 2", first, second)
	}
	r = newRig(t, Policy{Floor: 1, Max: 20, Choices: []Choice{small}}, shapedTier("t"))
	r.reportShort("t", jobs(8))
	step(t, r)
	step(t, r)
	if got := len(r.first.requests()); got != 1 {
		t.Fatalf("no choice holds the work: ordered %d hosts, want the floor's 1", got)
	}
}

// HOSTS OF ANOTHER SIZE COMING FOR THE WORK TAKE WHAT THEY OFFER: after the first choice
// ran out of stock with two of its hosts placed, the next choice is ordered for what
// those two will not take, by its own size.
func TestHostsOfAnotherSizeComingTakeWhatTheyOffer(t *testing.T) {
	t.Parallel()
	bigger := Choice{Source: "second", Shape: "s2.c2.small", Location: "PHX", VCPU: 32, Memory: 128 * config.GiB}
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice(), bigger}}, shapedTier("t"))
	r.first.answer = func(req hostsource.Request) (hostsource.Host, error) {
		if req.Order == "o-3" {
			return hostsource.Host{}, hostsource.ErrNoStock
		}

		return hostsource.Host{ID: "host-" + req.Order}, nil
	}
	r.reportShort("t", jobs(40))
	step(t, r)
	step(t, r)
	// Two hosts of four take eight jobs; thirty-two are left, four hosts of eight.
	if got := len(r.second.requests()); got != 4 {
		t.Fatalf("the next choice: ordered %d hosts of eight, want 4", got)
	}
	// A HOST COMING OF A SIZE BILLET HAS NOT MEASURED says nothing of what it takes, so
	// nothing more is ordered while it is coming.
	unsized := Choice{Source: "second", Shape: "s2.c2.small", Location: "PHX"}
	r = newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice(), unsized}}, shapedTier("t"))
	r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
		ID: "o-unsized", Source: "second", Scope: "second:acct", Shape: "s2.c2.small", Location: "PHX",
		Arch: config.ArchX64, State: alloc.PoolPlaced, HostID: "host-unsized", FirstAttempt: r.now, Updated: r.now,
	})
	r.reportShort("t", jobs(40))
	step(t, r)
	if got := len(r.first.requests()); got != 0 {
		t.Fatalf("an unmeasured host coming: ordered %d of the measured choice, want 0", got)
	}
}

// A HOST THAT RAN WORK SINCE IT JOINED HAS BEEN SEEN: the listener bought for it, so
// what waits now is what it could not take, and the pool grows beside it at once.
func TestAJoinedHostThatRanWorkIsNotStillComing(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.reportShort("t", jobs(8))
	step(t, r)
	r.joinPlaced("o-1")
	r.joinPlaced("o-2")
	r.now = r.now.Add(time.Minute)
	r.ledger.idleSince["o-1"], r.ledger.idleSince["o-2"] = r.now, r.now
	r.reportShort("t", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 4 {
		t.Fatalf("two hosts that ran work and still eight waiting: %d ordered in all, want 4", got)
	}
}

// A HOST COMING TAKES ITS OFFER ONCE: what one tier's work takes of it is not there for
// the next tier's.
func TestAHostComingIsFilledOnce(t *testing.T) {
	t.Parallel()
	// Each pair of tiers fills the host coming by one dimension: vCPU, then memory.
	for _, shape := range []struct {
		vcpu   int
		memory config.ByteSize
	}{{4, 4 * config.GiB}, {1, 16 * config.GiB}} {
		narrow := func(label string) config.Tier {
			t := firecrackerTier(label)
			t.VCPU, t.Memory = shape.vcpu, shape.memory

			return t
		}
		r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, narrow("a"), narrow("b"))
		r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
			ID: "o-coming", Source: "first", Scope: "first:us-west-2", Shape: "z1d.metal", Arch: config.ArchX64,
			State: alloc.PoolPlaced, HostID: "host-coming", FirstAttempt: r.now, Updated: r.now,
		})
		r.reportShort("a", jobs(4))
		r.reportShort("b", jobs(4))
		step(t, r)
		if got := len(r.first.requests()); got != 1 {
			t.Fatalf("one host of 16 vCPU and 64 GiB coming for two tiers that fill it each, %d vCPU and %s a job: "+
				"ordered %d more, want 1", shape.vcpu, shape.memory, got)
		}
	}
}

// A JOIN NOT KNOWN TO BE SEEN STOPS GROWTH FOR DEMAND: a listing of the joined hosts that
// failed could hide a host about to take the work, so the step orders nothing for it.
func TestAJoinThatCannotBeReadOrdersNothingForDemand(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Floor: 1, Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.ledger.idleErr = errors.New("the ledger is busy")
	r.reportShort("t", jobs(8))
	if err := r.pool.Step(t.Context()); !errors.Is(err, r.ledger.idleErr) {
		t.Fatalf("a step that could not read the joined hosts answered %v", err)
	}
	// THE FLOOR IS STILL KEPT, and nothing more ordered for the work.
	if got := len(r.first.requests()); got != 1 {
		t.Fatalf("ordered %d hosts with the joins not known, want the floor's 1", got)
	}
}

// NOTHING TO ORDER, NOTHING SAID: an architecture with no demand and its floor kept does
// not warn of choices refused, which would say it every step.
func TestAStepWithNothingToOrderSaysNothingOfRefusals(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	r := newRig(t, Policy{Max: 4, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.pool.log = slog.New(slog.NewTextHandler(&logs, nil))
	r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
		ID: "o-refused", Source: "first", Scope: "first:us-west-2", Shape: "z1d.metal", Arch: config.ArchX64,
		State: alloc.PoolRefused, FirstAttempt: r.now, Updated: r.now,
	})
	r.reportQuiet("t", 0)
	step(t, r)
	if strings.Contains(logs.String(), "refused recently") {
		t.Fatalf("a step with nothing to order warned of refusals:\n%s", logs.String())
	}
	r.reportShort("t", jobs(8))
	step(t, r)
	if !strings.Contains(logs.String(), "every choice for this architecture was refused recently") {
		t.Fatalf("a step with work to order and its only choice refused said nothing:\n%s", logs.String())
	}
	// AT ITS MAXIMUM, work waiting orders nothing either, so says nothing.
	logs.Reset()
	r = newRig(t, Policy{Max: 1, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.pool.log = slog.New(slog.NewTextHandler(&logs, nil))
	r.joined("o-full", "i-full", false)
	r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
		ID: "o-refused", Source: "first", Scope: "first:us-west-2", Shape: "z1d.metal", Arch: config.ArchX64,
		State: alloc.PoolRefused, FirstAttempt: r.now, Updated: r.now,
	})
	r.reportShort("t", jobs(8))
	step(t, r)
	if strings.Contains(logs.String(), "refused recently") {
		t.Fatalf("a step at its maximum warned of refusals:\n%s", logs.String())
	}
}

// metalChoice is an unsized choice whose type's own size is known: a z1d.metal, 48 vCPU
// and 384 GiB, its share never measured.
func metalChoice() Choice {
	return Choice{Source: "first", Shape: "z1d.metal", WholeVCPU: 48, WholeMemory: 384 * config.GiB}
}

// A TIER NO CHOICE HOLDS BLOCKS NO OTHER: each tier's work is judged apart, so a tier
// wider than every pool host (one the deployment's own hosts run) waiting beside a narrow
// one leaves the narrow one's hosts ordered.
func TestATierNoChoiceHoldsDoesNotStopTheOthers(t *testing.T) {
	t.Parallel()
	nested := Choice{Source: "first", Shape: "m8id.xlarge", VCPU: 3, Memory: 10 * config.GiB,
		WholeVCPU: 4, WholeMemory: 16 * config.GiB}
	small := firecrackerTier("small")
	small.VCPU, small.Memory = 2, 8*config.GiB
	wide := firecrackerTier("wide")
	wide.VCPU, wide.Memory = 64, 256*config.GiB
	r := newRig(t, Policy{Max: 20, Choices: []Choice{nested}}, small, wide)
	r.reportShort("small", jobs(8))
	r.reportShort("wide", jobs(4))
	step(t, r)
	if got := len(r.first.requests()); got != 8 {
		t.Fatalf("eight narrow jobs beside a tier no host holds: ordered %d hosts, want 8", got)
	}
}

// AN UNSIZED CHOICE IS STILL HELD TO ITS TYPE'S OWN SIZE: a shape larger than the whole
// host is never ordered for, one at a time or otherwise, counted or not; a shape it could
// hold is ordered one at a time, its share unmeasured.
func TestAnUnsizedChoiceIsHeldToItsTypesSize(t *testing.T) {
	t.Parallel()
	wide := firecrackerTier("wide")
	wide.VCPU, wide.Memory = 64, 256*config.GiB
	for name, unstarted := range map[string]*int{"counted": jobs(4), "uncounted": nil} {
		r := newRig(t, Policy{Max: 20, Choices: []Choice{metalChoice()}}, wide)
		r.reportShort("wide", unstarted)
		step(t, r)
		step(t, r)
		if got := len(r.first.requests()); got != 0 {
			t.Errorf("%s: a 64-vCPU tier beside a 48-vCPU metal choice: ordered %d hosts, want 0", name, got)
		}
	}
	r := newRig(t, Policy{Max: 20, Choices: []Choice{metalChoice()}}, shapedTier("t"))
	r.reportShort("t", jobs(40))
	step(t, r)
	step(t, r)
	if got := len(r.first.requests()); got != 1 {
		t.Fatalf("a 4-vCPU tier beside the metal choice: ordered %d hosts over two steps, want 1", got)
	}
}

// WORK THE CEILING LEAVES NOTHING TO BUY FOR IS NO SHORTAGE, on an unsized choice too,
// which would otherwise order one host for it.
func TestWorkTheCeilingLeavesNothingForOrdersNothing(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{metalChoice()}}, shapedTier("t"))
	r.pool.cfg.CeilingVCPU, r.pool.cfg.CeilingMemory = 2, 1024*config.GiB
	r.reportShort("t", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 0 {
		t.Fatalf("a 4-vCPU tier under a 2-vCPU ceiling: ordered %d hosts, want 0", got)
	}
}

// EVERY LEASE A TIER HOLDS COUNTS AGAINST ITS CAP, in whichever phase its report has it,
// and the ceiling's memory binds as its vCPU does.
func TestEveryLeaseATierHoldsCountsAgainstItsCap(t *testing.T) {
	t.Parallel()
	one := Choice{Source: "first", Shape: "z1d.metal", VCPU: 4, Memory: 16 * config.GiB}
	capped := shapedTier("t")
	capped.MaxConcurrent = 10
	r := newRig(t, Policy{Max: 20, Choices: []Choice{one}}, capped)
	r.ledger.reports["t"] = alloc.TierCapacity{
		ObservedAt: r.now.UTC().Format(time.RFC3339Nano),
		Discovery:  1, Pending: 1, Launching: 1, Idle: 1, Running: 1, Cleanup: 1, Unknown: 1,
		Listener: alloc.ListenerCapacity{HostShortage: true, Unstarted: jobs(60)},
	}
	step(t, r)
	if got := len(r.first.requests()); got != 3 {
		t.Fatalf("a cap of ten holding seven, one job a host: ordered %d hosts, want 3", got)
	}
	r = newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.pool.cfg.CeilingVCPU, r.pool.cfg.CeilingMemory = 1024, 80*config.GiB
	r.reportShort("t", jobs(60))
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("sixty waiting under a ceiling of 80 GiB: ordered %d hosts, want 2 (five jobs)", got)
	}
}

// WITH NO CHOICE THAT HOLDS THE WORK AND NO FLOOR, nothing is ordered at all.
func TestNoChoiceThatHoldsTheWorkAndNoFloorOrdersNothing(t *testing.T) {
	t.Parallel()
	small := Choice{Source: "first", Shape: "m8id.xlarge", VCPU: 3, Memory: 10 * config.GiB}
	r := newRig(t, Policy{Max: 20, Choices: []Choice{small}}, shapedTier("t"))
	r.reportShort("t", jobs(8))
	step(t, r)
	step(t, r)
	if got := len(r.first.requests()); got != 0 {
		t.Fatalf("no choice holds a 4-vCPU tier and no floor: ordered %d hosts, want 0", got)
	}
}

// A JOINED HOST STILL SETTLING TAKES ITS OWN OFFER, no more: work beyond what it and the
// rest coming will take is ordered for at once, before the demand has seen the join.
func TestASettlingHostTakesItsOwnOfferAlone(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.reportShort("t", jobs(8))
	step(t, r)
	r.joinPlaced("o-1")
	r.joinPlaced("o-2")
	r.reportShort("t", jobs(20))
	step(t, r)
	if got := len(r.first.requests()); got != 5 {
		t.Fatalf("two hosts settling and twenty jobs waiting: %d ordered in all, want 5", got)
	}
}

// AN UNSIZED CHOICE'S HOST SETTLING IS COMING TOO: one at a time means none more until
// the demand has seen the one that joined.
func TestAnUnsizedChoicesSettlingHostIsStillComing(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{metalChoice()}}, shapedTier("t"))
	r.reportShort("t", jobs(40))
	step(t, r)
	r.joinPlaced("o-1")
	step(t, r)
	if got := len(r.first.requests()); got != 1 {
		t.Fatalf("an unsized host just joined: %d ordered in all, want 1", got)
	}
}

// A TIER'S CAP BOUNDS ITS COUNT, and so does what GitHub has waiting: four waiting under a
// cap that leaves eight is four.
func TestATiersCountIsTheLessOfItsWaitingAndItsCap(t *testing.T) {
	t.Parallel()
	capped := shapedTier("t")
	capped.MaxConcurrent = 10
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, capped)
	r.ledger.reports["t"] = alloc.TierCapacity{
		ObservedAt: r.now.UTC().Format(time.RFC3339Nano), Running: 2,
		Listener: alloc.ListenerCapacity{HostShortage: true, Unstarted: jobs(4)},
	}
	step(t, r)
	if got := len(r.first.requests()); got != 1 {
		t.Fatalf("four waiting, a cap leaving eight: ordered %d hosts, want 1", got)
	}
}

// A CHOICE SHORT OF A SHAPE BY ONE DIMENSION ALONE IS PASSED OVER, either one; one exactly
// its size is not.
func TestAChoiceShortByOneDimensionIsPassedOver(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		choice Choice
		want   int
	}{
		"short of vCPU":    {Choice{Source: "first", Shape: "z1d.metal", VCPU: 3, Memory: 64 * config.GiB}, 0},
		"short of memory":  {Choice{Source: "first", Shape: "z1d.metal", VCPU: 16, Memory: 10 * config.GiB}, 0},
		"exactly its size": {Choice{Source: "first", Shape: "z1d.metal", VCPU: 4, Memory: 16 * config.GiB}, 3},
	} {
		r := newRig(t, Policy{Max: 20, Choices: []Choice{c.choice}}, shapedTier("t"))
		r.reportShort("t", jobs(3))
		step(t, r)
		if got := len(r.first.requests()); got != c.want {
			t.Errorf("%s: a 4-vCPU, 16 GiB tier: ordered %d hosts, want %d", name, got, c.want)
		}
	}
}

// THE CEILING IS SHARED: what one tier's work takes of it is not there for the next.
func TestTheCeilingIsSharedByTheTiers(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("a"), shapedTier("b"))
	r.pool.cfg.CeilingVCPU, r.pool.cfg.CeilingMemory = 20, 1024*config.GiB
	r.reportShort("a", jobs(8))
	r.reportShort("b", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("two tiers of eight under a ceiling of 20 vCPU: ordered %d hosts, want 2 (five jobs)", got)
	}
}

// A HOST COMING IS COUNTED AT ITS OWN SHAPE'S OFFER, by its source and shape together,
// and one of a shape no choice names now says nothing of what it takes.
func TestAHostComingIsCountedAtItsOwnShape(t *testing.T) {
	t.Parallel()
	coming := func(r *rig, shape string) {
		r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
			ID: "o-coming", Source: "first", Scope: "first:us-west-2", Shape: shape, Arch: config.ArchX64,
			State: alloc.PoolPlaced, HostID: "host-coming", FirstAttempt: r.now, Updated: r.now,
		})
	}
	bigger := Choice{Source: "first", Shape: "m6id.metal", VCPU: 32, Memory: 128 * config.GiB}
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice(), bigger}}, shapedTier("t"))
	coming(r, "m6id.metal")
	r.reportShort("t", jobs(16))
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("a host of eight coming for sixteen jobs: ordered %d hosts of four, want 2", got)
	}
	r = newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	coming(r, "m6id.metal")
	r.reportShort("t", jobs(16))
	step(t, r)
	if got := len(r.first.requests()); got != 0 {
		t.Fatalf("a host coming of a shape no choice names: ordered %d hosts, want 0", got)
	}
}

// A TIER ONLY A LATER CHOICE COULD PLACE IS ORDERED FOR BESIDE ONE AN EARLIER CHOICE CAN,
// in the same step: each tier's work goes to the first choice whose host could place it.
func TestEachTiersWorkGoesToTheFirstChoiceThatCouldPlaceIt(t *testing.T) {
	t.Parallel()
	nested := Choice{Source: "first", Shape: "m8id.xlarge", VCPU: 3, Memory: 10 * config.GiB,
		WholeVCPU: 4, WholeMemory: 16 * config.GiB}
	bigger := Choice{Source: "second", Shape: "s2.c2.small", Location: "PHX", VCPU: 16, Memory: 64 * config.GiB}
	narrow := firecrackerTier("narrow")
	narrow.VCPU, narrow.Memory = 2, 8*config.GiB
	wide := firecrackerTier("wide")
	wide.VCPU, wide.Memory = 8, 32*config.GiB
	r := newRig(t, Policy{Max: 20, Choices: []Choice{nested, bigger}}, narrow, wide)
	r.reportShort("narrow", jobs(3))
	r.reportShort("wide", jobs(4))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 3 || second != 2 {
		t.Fatalf("three narrow jobs and four wide: ordered %d of the small choice and %d of the large, want 3 and 2",
			first, second)
	}
	// THE MAXIMUM IS SHARED by the choices a step orders from.
	r = newRig(t, Policy{Max: 4, Choices: []Choice{nested, bigger}}, narrow, wide)
	r.reportShort("narrow", jobs(3))
	r.reportShort("wide", jobs(4))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 3 || second != 1 {
		t.Fatalf("a maximum of four: ordered %d of the small choice and %d of the large, want 3 and 1", first, second)
	}
}

// A DEMAND READ THAT FAILED FOR ONE TIER GROWS FOR NONE, whatever the tiers that could be
// read say: the floor is kept and nothing more ordered.
func TestADemandReadThatFailedForOneTierGrowsForNone(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("short"), shapedTier("stale"))
	r.reportShort("short", jobs(8))
	r.report("stale", false, 2*DefaultDemandFreshness, "")
	if err := r.pool.Step(t.Context()); !errors.Is(err, ErrDemandUnknown) {
		t.Fatalf("a step with one tier's report stale answered %v", err)
	}
	if got := len(r.first.requests()); got != 0 {
		t.Fatalf("ordered %d hosts for the tier that could be read, want 0", got)
	}
}

// A CHOICE'S MEASURED OFFER DECIDES BEFORE ITS TYPE'S SIZE: a shape within the type but
// past what its host offers its guests is not one it could place.
func TestAChoicesOfferDecidesBeforeItsSize(t *testing.T) {
	t.Parallel()
	nested := Choice{Source: "first", Shape: "m8id.xlarge", VCPU: 3, Memory: 10 * config.GiB,
		WholeVCPU: 4, WholeMemory: 16 * config.GiB}
	r := newRig(t, Policy{Max: 20, Choices: []Choice{nested}}, shapedTier("t"))
	r.reportShort("t", jobs(4))
	step(t, r)
	step(t, r)
	if got := len(r.first.requests()); got != 0 {
		t.Fatalf("a 4-vCPU, 16 GiB tier on a choice offering 3 and 10: ordered %d hosts, want 0", got)
	}
}

// AN UNSIZED TYPE'S SIZE BOUNDS IT ON EITHER DIMENSION, and a shape exactly its size is
// one it could place.
func TestAnUnsizedTypesSizeBoundsEitherDimension(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		vcpu   int
		memory config.ByteSize
		want   int
	}{
		"past its vCPU":    {64, 16 * config.GiB, 0},
		"past its memory":  {4, 512 * config.GiB, 0},
		"exactly its size": {48, 384 * config.GiB, 1},
	} {
		tier := firecrackerTier("t")
		tier.VCPU, tier.Memory = c.vcpu, c.memory
		r := newRig(t, Policy{Max: 20, Choices: []Choice{metalChoice()}}, tier)
		r.reportShort("t", jobs(2))
		step(t, r)
		if got := len(r.first.requests()); got != c.want {
			t.Errorf("%s: ordered %d hosts, want %d", name, got, c.want)
		}
	}
}

// THE CEILING'S MEMORY IS SHARED BY THE TIERS AS ITS vCPU IS.
func TestTheCeilingsMemoryIsSharedByTheTiers(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("a"), shapedTier("b"))
	r.pool.cfg.CeilingVCPU, r.pool.cfg.CeilingMemory = 1024, 80*config.GiB
	r.reportShort("a", jobs(8))
	r.reportShort("b", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("two tiers of eight under a ceiling of 80 GiB: ordered %d hosts, want 2 (five jobs)", got)
	}
}

// smallAndBig are two choices of different sizes: a nested type offering 3 vCPU and 10
// GiB of its 4 and 16, and a 16-vCPU, 64-GiB host from the second source.
func smallAndBig() (Choice, Choice) {
	return Choice{Source: "first", Shape: "z1d.metal", VCPU: 3, Memory: 10 * config.GiB,
			WholeVCPU: 4, WholeMemory: 16 * config.GiB},
		Choice{Source: "second", Shape: "s2.c2.small", Location: "PHX", VCPU: 16, Memory: 64 * config.GiB}
}

// shapedAs is a Firecracker tier of a shape.
func shapedAs(label string, vcpu int, memory config.ByteSize) config.Tier {
	t := firecrackerTier(label)
	t.VCPU, t.Memory = vcpu, memory

	return t
}

// A HOST COMING TAKES FROM ITS OWN CHOICE'S PART: bigger hosts on their way for the wide
// work are not credited with the narrow work small hosts that joined were ordered for, so
// nothing more is ordered while both are coming.
func TestAHostComingTakesFromItsOwnChoicesPart(t *testing.T) {
	t.Parallel()
	small, big := smallAndBig()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{small, big}}, shapedAs("narrow", 2, 8*config.GiB),
		shapedAs("wide", 8, 32*config.GiB))
	r.reportShort("narrow", jobs(3))
	r.reportShort("wide", jobs(4))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 3 || second != 2 {
		t.Fatalf("the first step ordered %d small and %d big, want 3 and 2", first, second)
	}
	for _, req := range r.first.requests() {
		r.joinPlaced(req.Order)
	}
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 3 || second != 2 {
		t.Fatalf("with the small hosts settling and the big ones on their way: %d small and %d big in all, "+
			"want 3 and 2", first, second)
	}
}

// ONE HOST FOR EACH PART BEFORE MORE FOR ANY: a surge that would fill the maximum with one
// choice's hosts leaves room for the part only a later choice could place.
func TestEachPartGetsAHostBeforeAnyGetsMore(t *testing.T) {
	t.Parallel()
	small, big := smallAndBig()
	r := newRig(t, Policy{Max: 3, Choices: []Choice{small, big}}, shapedAs("narrow", 2, 8*config.GiB),
		shapedAs("wide", 8, 32*config.GiB))
	r.reportShort("narrow", jobs(4))
	r.reportShort("wide", jobs(1))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 2 || second != 1 {
		t.Fatalf("a maximum of three: ordered %d small and %d big, want 2 and 1", first, second)
	}
}

// AN ANSWER NOT KNOWN ENDS THE STEP'S ORDERS, every part's: the next choice is not ordered
// from in the same step, since the unknown order may hold a host already.
func TestAnAnswerNotKnownEndsEveryPartsOrders(t *testing.T) {
	t.Parallel()
	small, big := smallAndBig()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{small, big}}, shapedAs("narrow", 2, 8*config.GiB),
		shapedAs("wide", 8, 32*config.GiB))
	r.first.answer = func(hostsource.Request) (hostsource.Host, error) {
		return hostsource.Host{}, errors.New("the connection was reset")
	}
	r.reportShort("narrow", jobs(3))
	r.reportShort("wide", jobs(4))
	step(t, r)
	if second := len(r.second.requests()); second != 0 {
		t.Fatalf("an answer not known from the first choice, then %d orders of the second in the same step", second)
	}
}

// EACH PART WHOSE NEED CANNOT BE TOLD GETS ITS OWN HOST, one at a time while none is
// coming for it, and a host coming for one part of a size billet does not know stops no
// other part's count.
func TestEachUntoldPartGrowsOnItsOwn(t *testing.T) {
	t.Parallel()
	smallMetal := Choice{Source: "first", Shape: "z1d.metal", WholeVCPU: 8, WholeMemory: 32 * config.GiB}
	bigMetal := Choice{Source: "second", Shape: "s2.c2.small", Location: "PHX", WholeVCPU: 48, WholeMemory: 384 * config.GiB}
	r := newRig(t, Policy{Max: 20, Choices: []Choice{smallMetal, bigMetal}}, shapedTier("narrow"),
		shapedAs("wide", 16, 64*config.GiB))
	r.reportShort("narrow", jobs(8))
	r.reportShort("wide", jobs(8))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 1 || second != 1 {
		t.Fatalf("two unsized parts: ordered %d and %d, want one each", first, second)
	}
	// An unsized big host on its way for the wide work leaves the sized narrow work counted.
	sized := Choice{Source: "first", Shape: "z1d.metal", VCPU: 16, Memory: 64 * config.GiB}
	r = newRig(t, Policy{Max: 20, Choices: []Choice{sized, bigMetal}}, shapedTier("narrow"),
		shapedAs("wide", 32, 128*config.GiB))
	r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
		ID: "o-big", Source: "second", Scope: "second:acct", Shape: "s2.c2.small", Location: "PHX",
		Arch: config.ArchX64, State: alloc.PoolPlaced, HostID: "host-big", FirstAttempt: r.now, Updated: r.now,
	})
	r.reportShort("narrow", jobs(8))
	r.reportShort("wide", jobs(1))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 2 || second != 0 {
		t.Fatalf("an unsized host coming for the wide work: ordered %d sized and %d unsized, want 2 and 0",
			first, second)
	}
}

// EVERY CHOICE REFUSED IS SAID ONCE A STEP, and only when something waits to be ordered.
func TestEveryChoiceRefusedIsSaidOnceAStep(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	r := newRig(t, Policy{Floor: 2, Max: 4, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.pool.log = slog.New(slog.NewTextHandler(&logs, nil))
	r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
		ID: "o-refused", Source: "first", Scope: "first:us-west-2", Shape: "z1d.metal", Arch: config.ArchX64,
		State: alloc.PoolRefused, FirstAttempt: r.now, Updated: r.now,
	})
	r.reportShort("t", jobs(8))
	step(t, r)
	if got := strings.Count(logs.String(), "every choice for this architecture was refused recently"); got != 1 {
		t.Fatalf("said %d times in one step, want once:\n%s", got, logs.String())
	}
}

// A HOST NOTHING WAITING COULD USE IS RELEASED, though work waits that only another
// choice's host could place; work it could place keeps it.
func TestAnIdleHostNothingWaitingCouldUseIsReleased(t *testing.T) {
	t.Parallel()
	small, big := smallAndBig()
	for name, c := range map[string]struct {
		vcpu   int
		memory config.ByteSize
		want   int
	}{
		"only the big choice could place it": {8, 32 * config.GiB, 1},
		"the small host could place it":      {2, 8 * config.GiB, 0},
		"no choice could place it":           {64, 256 * config.GiB, 1},
	} {
		r := shrinkRig(t, Policy{Max: 4, Choices: []Choice{small, big}}, map[string]time.Duration{"o-a": time.Hour})
		r.pool.cfg.Tiers = append(r.pool.cfg.Tiers, shapedAs("waiting", c.vcpu, c.memory))
		// COUNTED AND WAITING, its poll answered, but not short of hosts: nothing is ordered
		// for it, and shrinking alone judges it.
		r.reportAnswered("waiting", 1, 0)
		step(t, r)
		if got := len(asked(r)); got != c.want {
			t.Errorf("%s: asked the release of %d idle small hosts, want %d", name, got, c.want)
		}
	}
}

// A PART WITH NOTHING COMING FOR IT GROWS, whatever is coming for another: an unsized
// host on its way for the narrow work does not hold the wide work back.
func TestAPartWithNothingComingForItGrows(t *testing.T) {
	t.Parallel()
	smallMetal := Choice{Source: "first", Shape: "z1d.metal", WholeVCPU: 8, WholeMemory: 32 * config.GiB}
	bigMetal := Choice{Source: "second", Shape: "s2.c2.small", Location: "PHX", WholeVCPU: 48, WholeMemory: 384 * config.GiB}
	r := newRig(t, Policy{Max: 20, Choices: []Choice{smallMetal, bigMetal}}, shapedTier("narrow"),
		shapedAs("wide", 16, 64*config.GiB))
	r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
		ID: "o-small", Source: "first", Scope: "first:us-west-2", Shape: "z1d.metal", Arch: config.ArchX64,
		State: alloc.PoolPlaced, HostID: "host-small", FirstAttempt: r.now, Updated: r.now,
	})
	r.reportShort("narrow", jobs(8))
	r.reportShort("wide", jobs(8))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 0 || second != 1 {
		t.Fatalf("a small host coming for the narrow work: ordered %d small and %d big, want 0 and 1", first, second)
	}
}

// EVERY CHOICE REFUSED IS NOT SAID when nothing waits to be ordered: work the ceiling left
// nothing to buy for is none.
func TestEveryChoiceRefusedIsNotSaidWithNothingToOrder(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	r := newRig(t, Policy{Max: 4, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.pool.log = slog.New(slog.NewTextHandler(&logs, nil))
	r.pool.cfg.CeilingVCPU, r.pool.cfg.CeilingMemory = 2, 1024*config.GiB
	r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
		ID: "o-refused", Source: "first", Scope: "first:us-west-2", Shape: "z1d.metal", Arch: config.ArchX64,
		State: alloc.PoolRefused, FirstAttempt: r.now, Updated: r.now,
	})
	r.reportShort("t", jobs(8))
	step(t, r)
	if strings.Contains(logs.String(), "refused recently") {
		t.Fatalf("a step with nothing it could buy for warned of refusals:\n%s", logs.String())
	}
}

// A TIER NO CHOICE COULD PLACE SPENDS NONE OF THE CEILING, which a tier the pool could
// serve then has whole.
func TestATierNoChoiceCouldPlaceSpendsNoneOfTheCeiling(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedAs("wide", 64, 256*config.GiB),
		shapedTier("narrow"))
	r.pool.cfg.CeilingVCPU, r.pool.cfg.CeilingMemory = 64, 1024*config.GiB
	r.reportShort("wide", jobs(1))
	r.reportShort("narrow", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("a 64-vCPU tier no choice holds beside eight 4-vCPU jobs, under 64 vCPU: ordered %d, want 2", got)
	}
}

// A HOST COMING IS NEVER ORDERED FOR TWICE: once a refused choice's backoff passes and the
// work splits between the choices again, big hosts ordered for all of it while the small
// choice was refused still cover the narrow work with their room left, so no small host
// is ordered for it.
func TestAHostsRoomLeftCoversAnotherPartsWork(t *testing.T) {
	t.Parallel()
	small, big := smallAndBig()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{small, big}}, shapedAs("narrow", 2, 8*config.GiB),
		shapedAs("wide", 8, 32*config.GiB))
	refused := alloc.PoolOrder{
		ID: "o-refused", Source: "first", Scope: "first:us-west-2", Shape: "z1d.metal", Arch: config.ArchX64,
		State: alloc.PoolRefused, FirstAttempt: r.now, Updated: r.now,
	}
	r.ledger.orders = append(r.ledger.orders, refused)
	r.reportShort("narrow", jobs(8))
	r.reportShort("wide", jobs(4))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 0 || second != 3 {
		t.Fatalf("with the small choice refused: ordered %d small and %d big, want 0 and 3", first, second)
	}
	r.now = r.now.Add(r.pool.cfg.RefusalBackoff)
	r.reportShort("narrow", jobs(8))
	r.reportShort("wide", jobs(4))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 0 || second != 3 {
		t.Fatalf("the backoff passed, three big hosts coming: %d small and %d big in all, want 0 and 3", first, second)
	}
}

// A SHAPE NO CHOICE NAMES NOW, coming, could be serving any part, so no part grows for it.
func TestAHostComingOfAShapeNoChoiceNamesHoldsEveryPart(t *testing.T) {
	t.Parallel()
	small, big := smallAndBig()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{small, big}}, shapedAs("narrow", 2, 8*config.GiB),
		shapedAs("wide", 8, 32*config.GiB))
	r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
		ID: "o-old", Source: "first", Scope: "first:us-west-2", Shape: "m6id.metal", Arch: config.ArchX64,
		State: alloc.PoolPlaced, HostID: "host-old", FirstAttempt: r.now, Updated: r.now,
	})
	r.reportShort("narrow", jobs(3))
	r.reportShort("wide", jobs(4))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 0 || second != 0 {
		t.Fatalf("a host of a shape no choice names coming: ordered %d small and %d big, want none", first, second)
	}
}

// A HOST IS JUDGED BY ITS OWN CHOICE when the pool shrinks: an idle big host is kept for
// work only a big host could place, and an idle small one is not.
func TestAnIdleHostIsJudgedByItsOwnChoice(t *testing.T) {
	t.Parallel()
	small, big := smallAndBig()
	r := shrinkRig(t, Policy{Max: 4, Choices: []Choice{small, big}}, map[string]time.Duration{})
	for _, o := range []alloc.PoolOrder{
		{ID: "o-small", Source: "first", Scope: "first:us-west-2", Shape: "z1d.metal"},
		{ID: "o-big", Source: "second", Scope: "second:acct", Shape: "s2.c2.small", Location: "PHX"},
	} {
		o.Arch, o.State, o.HostID, o.NodeName = config.ArchX64, alloc.PoolPlaced, "host-"+o.ID, alloc.PoolNodeName(o.ID)
		o.FirstAttempt, o.Updated = r.now, r.now
		r.ledger.orders = append(r.ledger.orders, o)
		r.ledger.idleSince[o.ID] = r.now.Add(-time.Hour)
	}
	// THE BIG HOST IDLE LONGEST, so it would be the one released were it judged as small.
	r.ledger.idleSince["o-big"] = r.now.Add(-2 * time.Hour)
	r.second.confirmsGone = true
	r.pool.cfg.Tiers = append(r.pool.cfg.Tiers, shapedAs("waiting", 8, 32*config.GiB))
	r.reportAnswered("waiting", 1, 0)
	step(t, r)
	if got := asked(r); !slices.Equal(got, []string{"o-small"}) {
		t.Fatalf("asked the release of %v, want the small host alone", got)
	}
}

// EVERY CHOICE REFUSED IS SAID when the floor alone has something to order.
func TestEveryChoiceRefusedIsSaidForTheFloorAlone(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	r := newRig(t, Policy{Floor: 1, Max: 4, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.pool.log = slog.New(slog.NewTextHandler(&logs, nil))
	r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
		ID: "o-refused", Source: "first", Scope: "first:us-west-2", Shape: "z1d.metal", Arch: config.ArchX64,
		State: alloc.PoolRefused, FirstAttempt: r.now, Updated: r.now,
	})
	r.reportQuiet("t", 0)
	step(t, r)
	if !strings.Contains(logs.String(), "every choice for this architecture was refused recently") {
		t.Fatalf("a floor short with its only choice refused said nothing:\n%s", logs.String())
	}
}

// A PART AN OTHER CHOICE'S HOST COVERS HAS SOMETHING COMING: an unsized choice's work that
// a sized host's room left will take orders nothing more for it.
func TestAPartAnotherChoicesHostCoversHasSomethingComing(t *testing.T) {
	t.Parallel()
	_, big := smallAndBig()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{metalChoice(), big}}, shapedTier("narrow"))
	r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
		ID: "o-big", Source: "second", Scope: "second:acct", Shape: "s2.c2.small", Location: "PHX",
		Arch: config.ArchX64, State: alloc.PoolPlaced, HostID: "host-big", FirstAttempt: r.now, Updated: r.now,
	})
	r.reportShort("narrow", jobs(4))
	step(t, r)
	if got := len(r.first.requests()); got != 0 {
		t.Fatalf("four jobs a big host coming will take: ordered %d metal hosts, want 0", got)
	}
}

// A STEP THAT ORDERED ON AN ARCHITECTURE RELEASES NOTHING THERE: the orders shrinking
// would read were read before the step sent its own.
func TestAStepThatOrderedReleasesNothing(t *testing.T) {
	t.Parallel()
	small, big := smallAndBig()
	r := shrinkRig(t, Policy{Max: 4, Choices: []Choice{small, big}}, map[string]time.Duration{"o-a": time.Hour})
	r.pool.cfg.Tiers = append(r.pool.cfg.Tiers, shapedAs("wide", 8, 32*config.GiB))
	now := r.now.UTC().Format(time.RFC3339Nano)
	one := 1
	r.ledger.reports["wide"] = alloc.TierCapacity{ObservedAt: now, Listener: alloc.ListenerCapacity{
		HostShortage: true, Unstarted: &one, AnsweredAt: now,
	}}
	step(t, r)
	if got := len(r.second.requests()); got != 1 {
		t.Fatalf("ordered %d big hosts for the wide work, want 1", got)
	}
	if got := asked(r); len(got) != 0 {
		t.Fatalf("a step that ordered asked the release of %v", got)
	}
}

// ONE SOURCE'S SHAPE IN TWO LOCATIONS IS TWO CHOICES: a host coming from one location is
// its own part's, not the other's, nor a part of another source's, so neither orders
// past it.
func TestAHostComingIsMatchedByItsLocation(t *testing.T) {
	t.Parallel()
	phx := Choice{Source: "second", Shape: "s2.c2.small", Location: "PHX"}
	ash := Choice{Source: "second", Shape: "s2.c2.small", Location: "ASH"}
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice(), phx, ash}}, shapedTier("narrow"),
		shapedAs("wide", 32, 128*config.GiB))
	r.ledger.orders = append(r.ledger.orders,
		alloc.PoolOrder{ID: "o-refused", Source: "second", Scope: "second:acct", Shape: "s2.c2.small", Location: "PHX",
			Arch: config.ArchX64, State: alloc.PoolRefused, FirstAttempt: r.now, Updated: r.now},
		alloc.PoolOrder{ID: "o-ash", Source: "second", Scope: "second:acct", Shape: "s2.c2.small", Location: "ASH",
			Arch: config.ArchX64, State: alloc.PoolPlaced, HostID: "host-ash", FirstAttempt: r.now, Updated: r.now})
	r.reportShort("narrow", jobs(4))
	r.reportShort("wide", jobs(1))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 1 || second != 0 {
		t.Fatalf("an ASH host coming for the wide work, PHX refused: ordered %d sized and %d phoenixNAP, want 1 and 0",
			first, second)
	}
}

// ROOM THAT COVERS ONLY PART OF A PART'S WORK HOLDS NONE OF ITS GROWTH: an unsized
// choice's part a big host coming covers by half still grows one host at a time.
func TestRoomCoveringPartOfAPartHoldsNoneOfItsGrowth(t *testing.T) {
	t.Parallel()
	_, big := smallAndBig()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{metalChoice(), big}}, shapedTier("narrow"))
	r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
		ID: "o-big", Source: "second", Scope: "second:acct", Shape: "s2.c2.small", Location: "PHX",
		Arch: config.ArchX64, State: alloc.PoolPlaced, HostID: "host-big", FirstAttempt: r.now, Updated: r.now,
	})
	r.reportShort("narrow", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 1 {
		t.Fatalf("eight jobs, four of which a big host coming will take: ordered %d metal hosts, want 1", got)
	}
}

// A BLIND PART TAKES NO ROOM: a part waiting for a host of a size billet does not know
// orders nothing anyway, so the room a refused choice's host has goes to a part it
// covers.
func TestABlindPartTakesNoRoom(t *testing.T) {
	t.Parallel()
	smallMetal := Choice{Source: "first", Shape: "z1d.metal", WholeVCPU: 8, WholeMemory: 32 * config.GiB}
	big := Choice{Source: "second", Shape: "s2.c2.small", Location: "PHX", VCPU: 16, Memory: 64 * config.GiB}
	refused := Choice{Source: "second", Shape: "s2.c2.small", Location: "ASH", VCPU: 16, Memory: 64 * config.GiB}
	r := newRig(t, Policy{Max: 20, Choices: []Choice{smallMetal, big, refused}}, shapedTier("narrow"),
		shapedAs("wide", 16, 64*config.GiB))
	r.ledger.orders = append(r.ledger.orders,
		alloc.PoolOrder{ID: "o-small", Source: "first", Scope: "first:us-west-2", Shape: "z1d.metal",
			Arch: config.ArchX64, State: alloc.PoolPlaced, HostID: "host-small", FirstAttempt: r.now, Updated: r.now},
		alloc.PoolOrder{ID: "o-refused", Source: "second", Scope: "second:acct", Shape: "s2.c2.small", Location: "ASH",
			Arch: config.ArchX64, State: alloc.PoolRefused, FirstAttempt: r.now, Updated: r.now},
		alloc.PoolOrder{ID: "o-ash", Source: "second", Scope: "second:acct", Shape: "s2.c2.small", Location: "ASH",
			Arch: config.ArchX64, State: alloc.PoolPlaced, HostID: "host-ash", FirstAttempt: r.now, Updated: r.now})
	r.reportShort("narrow", jobs(4))
	r.reportShort("wide", jobs(1))
	step(t, r)
	if first, second := len(r.first.requests()), len(r.second.requests()); first != 0 || second != 0 {
		t.Fatalf("a blind narrow part and a wide one an ASH host covers: ordered %d and %d, want none", first, second)
	}
}

// A HOST ORDERED AT A LOCATION THE CONFIG HAS SINCE CHANGED is still its source and
// shape's, the same size: it takes its offer from that choice's part, and holds no
// part blind.
func TestAHostOrderedAtAnOldLocationIsStillItsShapes(t *testing.T) {
	t.Parallel()
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.ledger.orders = append(r.ledger.orders, alloc.PoolOrder{
		ID: "o-old", Source: "first", Scope: "first:us-west-2", Shape: "z1d.metal", Location: "us-west-2a",
		Arch: config.ArchX64, State: alloc.PoolPlaced, HostID: "host-old", FirstAttempt: r.now, Updated: r.now,
	})
	r.reportShort("t", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 1 {
		t.Fatalf("eight jobs, one host of four coming from an old location: ordered %d, want 1", got)
	}
}
