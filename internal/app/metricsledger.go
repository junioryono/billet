package app

import (
	"context"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/metrics"
	"github.com/junioryono/billet/internal/server"
	"github.com/junioryono/billet/internal/state"
)

// MetricsSource is what a role serves beside the runtime's metrics: gauges it
// reads afresh at every scrape, and observers it attaches to what it runs.
type MetricsSource struct {
	name     string
	families []metrics.Family
	read     func(context.Context) (metrics.Snapshot, error)
	// attach registers the source's event metrics and hands them to what
	// reports them, once the endpoint is serving.
	attach func(*metrics.Registry) error
}

// The ledger's write metrics report through state.Observer, which the ledger
// declares and internal/metrics satisfies without either importing the other.
var _ state.Observer = (*metrics.LedgerObserver)(nil)

// And the queue waits through alloc.QueueWaitObserver, the same way.
var _ alloc.QueueWaitObserver = (*metrics.QueueWaitObserver)(nil)

// And the listeners' times through server.ListenerObserver, the same way.
var _ server.ListenerObserver = (*metrics.ListenerObserver)(nil)

// ledgerScrapeTimeout bounds one scrape's reads of the ledger.
const ledgerScrapeTimeout = 5 * time.Second

// The control plane's gauges. Every one is a count or an age; no lease or job
// id is a label, so a series' cardinality is the tier list's and the fleet's.
const (
	familyTierLeases     = "billet_tier_leases"
	familyTierFloor      = "billet_tier_floor"
	familyTierHeadroom   = "billet_tier_headroom"
	familyTierAdvertised = "billet_tier_advertised"
	familyTierWaiting    = "billet_tier_waiting"
	familyTierWaitingFor = "billet_tier_waiting_seconds"
	familyTierReportAge  = "billet_tier_report_age_seconds"
	familyNodes          = "billet_nodes"
	familyJobReruns      = "billet_job_reruns"
	familyJobsStranded   = "billet_jobs_stranded"
	familyStrandedRecov  = "billet_stranded_recoveries"
	familyAlertNotices   = "billet_alert_notices"
	familyWebhooks       = "billet_application_webhook_deliveries"
)

// jobRerunWindow is how far back billet_job_reruns, billet_jobs_stranded and
// billet_stranded_recoveries count. A gauge rather than a
// counter, read from the ledger, so a restart does not lose or repeat one.
const jobRerunWindow = 24 * time.Hour

var ledgerFamilies = []metrics.Family{
	{Name: familyTierLeases, Labels: []string{"tier", "state"},
		Help: "Open leases by tier and what they are doing: discovery and pending capacity, launching, " +
			"idle and running runners, cleanup, or unknown (a lease whose state could not be established: " +
			"capacity the listener's report does not classify, or a runner whose record names another tier " +
			"or a status this does not know)."},
	{Name: familyTierFloor, Labels: []string{"tier"},
		Help: "The tier's configured floor: capacity held for it whatever else is running."},
	{Name: familyTierHeadroom, Labels: []string{"tier"},
		Help: "How many more of the tier's runners the allocator would grant right now."},
	{Name: familyTierAdvertised, Labels: []string{"tier"},
		Help: "The capacity the tier's listener last told GitHub, as its last completed exchange recorded it."},
	{Name: familyTierWaiting, Labels: []string{"tier"},
		Help: "How much of GitHub's assigned work the tier could not buy capacity for, as its listener last reported."},
	{Name: familyTierWaitingFor, Labels: []string{"tier"},
		Help: "How long the tier has been waiting for capacity, while it is."},
	{Name: familyTierReportAge, Labels: []string{"tier"},
		Help: "How old the tier listener's last published report is; a stopped listener's report only ages."},
	{Name: familyNodes, Labels: []string{"state"},
		Help: "Registered hosts by state: live, offline, or decommissioned."},
	{Name: familyJobReruns, Labels: []string{"tier", "decision"},
		Help: "Jobs billet disrupted in the last day, by tier and what was decided about re-running them; " +
			"failed is a re-run GitHub never accepted, and unconfirmed one it could not be read to confirm. " +
			"Absent where nothing was decided."},
	{Name: familyJobsStranded, Labels: []string{"tier"},
		Help: "Jobs GitHub stopped offering in the last day, by tier: launches billet could not start whose " +
			"job GitHub still lists queued with no runner and will not offer again (#911). Absent where none was."},
	{Name: familyStrandedRecov, Labels: []string{"tier", "state"},
		Help: "Recoveries of stranded jobs on tiers that set retry.stranded, by state: every one still under way " +
			"(cancelling, rerunning), and those that settled in the last day (recovered, superseded, failed, " +
			"expired). Absent where there is none."},
	{Name: familyAlertNotices, Labels: []string{"destination", "state"},
		Help: "Alert notices the ledger holds, by destination and state: pending, delivered, or failed, one " +
			"given up on. Settled notices are kept eight days. Absent where a destination was never owed one."},
	{Name: familyWebhooks, Labels: []string{"state"},
		Help: "Deliveries of applications' events to their webhooks the ledger holds, every application's, by " +
			"state: pending, delivered, or failed, one given up on after its tries or refused outright. Settled " +
			"deliveries are kept a week. Absent where no webhook was ever owed one."},
}

// LedgerMetrics is the control plane's ledger as metrics: each tier's capacity
// report and the registered hosts, read at every scrape through the reader
// pool, never the writer slot scheduling uses; and how the writes themselves
// went, told by the ledger as they happen.
func (cp *ControlPlane) LedgerMetrics() MetricsSource {
	return withEFSTunnels(withListenerTimings(ledgerSource(cp.allocator, cp.db, cp.cfg.Tiers), cp.listenerTimings),
		cp.allocator, cp.cfg, time.Now)
}

// withListenerTimings has a source also serve how long the listeners' loops take, told
// by the listeners as it happens.
func withListenerTimings(source MetricsSource, timings *server.ListenerTimings) MetricsSource {
	attach := source.attach

	source.attach = func(reg *metrics.Registry) error {
		if err := attach(reg); err != nil {
			return err
		}

		o, err := reg.ListenerObserver()
		if err != nil {
			return err
		}

		timings.Observe(o)

		return nil
	}

	return source
}

func ledgerSource(a *alloc.Allocator, db *state.DB, tiers []config.Tier) MetricsSource {
	return MetricsSource{
		name:     "ledger",
		families: ledgerFamilies,
		read:     ledgerSnapshot(a, tiers, time.Now),
		attach: func(reg *metrics.Registry) error {
			o, err := reg.LedgerObserver()
			if err != nil {
				return err
			}

			waits, err := reg.QueueWaitObserver()
			if err != nil {
				return err
			}

			db.Observe(o)
			a.ObserveQueueWaits(waits)

			return nil
		},
	}
}

func ledgerSnapshot(a *alloc.Allocator, tiers []config.Tier, now func() time.Time,
) func(context.Context) (metrics.Snapshot, error) {
	return func(ctx context.Context) (metrics.Snapshot, error) {
		snap := metrics.Snapshot{}

		add := func(family string, value float64, labels ...string) {
			snap[family] = append(snap[family], metrics.Sample{Labels: labels, Value: value})
		}

		// ONE SNAPSHOT FOR EVERY TIER, reading the fleet's leases once rather
		// than once per tier.
		reports, err := a.CapacityReports(ctx)
		if err != nil {
			return nil, err
		}

		// AFTER THE READ, so a report a listener published while it ran is not
		// younger than the clock it is compared with; one from a clock ahead of
		// this one is age zero, never negative.
		at := now()

		age := func(since time.Time) float64 { return max(at.Sub(since).Seconds(), 0) }

		for i := range tiers {
			label := tiers[i].Label

			report, ok := reports[label]
			if !ok {
				return nil, fmt.Errorf("tier %s has no capacity report", label)
			}

			// AN OBSERVATION THAT COULD NOT BE READ IS NOT ONE THAT SAYS NOTHING:
			// the source fails rather than report its tier idle.
			if report.ObservationError != "" {
				return nil, fmt.Errorf("tier %s: the listener's report could not be read: %s", label, report.ObservationError)
			}

			for state, n := range map[string]int{
				"discovery": report.Discovery, "pending": report.Pending, "launching": report.Launching,
				"idle": report.Idle, "running": report.Running, "cleanup": report.Cleanup, "unknown": report.Unknown,
			} {
				add(familyTierLeases, float64(n), label, state)
			}

			add(familyTierFloor, float64(report.Floor), label)
			add(familyTierHeadroom, float64(report.Headroom), label)

			// WHAT WAS NEVER RECORDED IS LEFT OUT, NOT REPORTED AS ZERO: a
			// listener that has published no report has said nothing about a
			// wait, and one that has completed no exchange has told GitHub
			// nothing billet knows of.
			observed, reported := parseLedgerTime(report.ObservedAt)
			if !reported {
				continue
			}

			add(familyTierReportAge, age(observed), label)
			add(familyTierWaiting, float64(report.Listener.Waiting), label)

			if report.Listener.Confirmed != nil {
				add(familyTierAdvertised, float64(*report.Listener.Confirmed), label)
			}

			if since, ok := parseLedgerTime(report.Listener.WaitingSince); ok && report.Listener.Waiting > 0 {
				add(familyTierWaitingFor, age(since), label)
			}
		}

		decisions, err := a.RerunDecisions(ctx, at.Add(-jobRerunWindow))
		if err != nil {
			return nil, fmt.Errorf("re-run decisions: %w", err)
		}

		for _, d := range decisions {
			add(familyJobReruns, float64(d.Jobs), d.Tier, string(d.Decision))
		}

		stranded, recoveries, err := a.StrandedCounts(ctx, at.Add(-jobRerunWindow))
		if err != nil {
			return nil, fmt.Errorf("stranded jobs: %w", err)
		}

		for _, c := range stranded {
			add(familyJobsStranded, float64(c.Jobs), c.Tier)
		}

		for _, c := range recoveries {
			add(familyStrandedRecov, float64(c.Recoveries), c.Tier, string(c.State))
		}

		notices, err := a.AlertNoticeCounts(ctx)
		if err != nil {
			return nil, fmt.Errorf("alert notices: %w", err)
		}

		for _, n := range notices {
			add(familyAlertNotices, float64(n.Notices), n.Destination, n.State)
		}

		deliveries, err := a.WebhookDeliveryCounts(ctx, "")
		if err != nil {
			return nil, fmt.Errorf("webhook deliveries: %w", err)
		}

		for state, n := range deliveries {
			add(familyWebhooks, float64(n), string(state))
		}

		nodes, err := a.RegisteredNodes(ctx)
		if err != nil {
			return nil, fmt.Errorf("registered nodes: %w", err)
		}

		counts := map[string]int{"live": 0, "offline": 0, "decommissioned": 0}

		for _, n := range nodes {
			switch {
			case n.Decommissioned != "":
				counts["decommissioned"]++
			case n.Live:
				counts["live"]++
			default:
				counts["offline"]++
			}
		}

		for state, n := range counts {
			add(familyNodes, float64(n), state)
		}

		return snap, nil
	}
}

// parseLedgerTime reads a timestamp the ledger or a listener recorded.
func parseLedgerTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}

	t, err := time.Parse(time.RFC3339Nano, s)

	return t, err == nil
}
