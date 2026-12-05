package pool

import (
	"bytes"
	"errors"
	"log/slog"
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

// joinPlaced marks a placed order joined at the rig's now: its node admitted, and, when
// idle, holding nothing since.
func (r *rig) joinPlaced(id string, idle bool) {
	r.ledger.mu.Lock()
	defer r.ledger.mu.Unlock()
	for i := range r.ledger.orders {
		if o := &r.ledger.orders[i]; o.ID == id {
			o.NodeName = alloc.PoolNodeName(id)
		}
	}
	if !idle {
		return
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
	r.joinPlaced("o-1", true)
	r.joinPlaced("o-2", true)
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
	r.joinPlaced("o-1", true)
	r.joinPlaced("o-2", true)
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
	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, shapedTier("t"))
	r.ledger.idleErr = errors.New("the ledger is busy")
	r.reportShort("t", jobs(8))
	if err := r.pool.Step(t.Context()); err == nil {
		t.Fatal("a step that could not read the joined hosts answered no error")
	}
	if got := len(r.first.requests()); got != 0 {
		t.Fatalf("ordered %d hosts with the joins not known, want 0", got)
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
	if !strings.Contains(logs.String(), "refused recently") {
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
