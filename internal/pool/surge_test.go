package pool

import (
	"errors"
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
		"capped by the maximum":   {10, 60, 10},
		"what the work needs":     {20, 60, 15},
		"a part host rounds up":   {20, 13, 4},
		"one job is one host":     {20, 1, 1},
		"none counted, still one": {20, 0, 1},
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
