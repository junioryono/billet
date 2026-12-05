package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/humanize"
	"github.com/junioryono/billet/internal/store/ceph"
)

// poolEvictor is what `billet cache evict` asks: the Ceph store, or a test's.
type poolEvictor interface {
	PoolFill(ctx context.Context) (ceph.PoolReading, error)
	PressurePlan(ctx context.Context) ([]ceph.PlannedGeneration, error)
	EvictTo(ctx context.Context, goal ceph.EvictGoal) (ceph.EvictToReport, error)
}

// openPoolEvictor opens the site's store for a node with a ceph block.
var openPoolEvictor = func(cfg *config.CephConfig) (poolEvictor, error) {
	client, err := ceph.New(*cfg)
	if err != nil {
		// NOT the typed nil: a nil *Client in the interface would pass a nil check.
		return nil, err
	}

	return client, nil
}

// planShown is how many generations a dry run names.
const planShown = 20

// cmdCacheEvict is `billet cache evict --to`: what pressure takes, taken now and down to
// a goal, on the node whose site's Ceph holds the cache pool (#1524).
func cmdCacheEvict(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet cache evict", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	to := fs.String("to", "", "how full the cache pool is left: a percentage of Ceph's percent_used, such as 40%, "+
		"or the bytes it stores, such as 1.5TiB")
	dryRun := fs.Bool("dry-run", false, "say what would be taken, in order, and take nothing")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	goal, err := parseEvictGoal(*to)
	if err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if cfg.Node.CachePoolFillPercent() == 0 {
		return fmt.Errorf("%s keeps this node's caches in no Ceph cache pool", *cfgPath)
	}

	client, err := openPoolEvictor(cfg.Node.Ceph)
	if err != nil {
		return err
	}

	if *dryRun {
		return planEviction(ctx, env.Stdout, client, goal, cfg.Node.Ceph.CachePool)
	}

	// A POOL IT COULD NOT READ AT ALL IS SAID BY THE ERROR ALONE, never as a fill of 0%.
	report, err := client.EvictTo(ctx, goal)
	if report.Read {
		printEviction(env.Stdout, cfg.Node.Ceph.CachePool, goal, report)
	}

	return err
}

// parseEvictGoal reads --to: a percentage with its sign, or a byte size.
func parseEvictGoal(to string) (ceph.EvictGoal, error) {
	to = strings.TrimSpace(to)
	if to == "" {
		return ceph.EvictGoal{}, errors.New("--to is required: a percentage such as 40% or a size such as 1.5TiB")
	}

	if percent, ok := strings.CutSuffix(to, "%"); ok {
		n, err := strconv.ParseFloat(percent, 64)
		if err != nil || math.IsNaN(n) || n < 0 || n >= 100 {
			return ceph.EvictGoal{}, fmt.Errorf("--to %q is not a percentage from 0 to below 100", to)
		}

		return ceph.EvictGoal{Fill: n / 100}, nil
	}

	// A UNIT, ALWAYS: a bare number is bytes to ParseByteSize, and `--to 40` meant as 40%
	// would otherwise take everything the pool could give up.
	last := to[len(to)-1]
	if (last < 'A' || last > 'Z') && (last < 'a' || last > 'z') {
		return ceph.EvictGoal{}, fmt.Errorf("--to %q has no unit; write a percentage such as 40%% or a size such "+
			"as 1.5TiB", to)
	}

	size, err := config.ParseByteSize(to)
	if err != nil || size <= 0 {
		return ceph.EvictGoal{}, fmt.Errorf("--to %q is neither a percentage such as 40%% nor a size such as "+
			"1.5TiB", to)
	}

	return ceph.EvictGoal{Stored: uint64(size)}, nil
}

// planEviction says what an eviction to goal would take, from the index alone.
func planEviction(ctx context.Context, w io.Writer, client poolEvictor, goal ceph.EvictGoal, pool string) error {
	reading, err := client.PoolFill(ctx)
	if err != nil {
		return err
	}

	fmt.Fprintf(w, "%s is %.1f%% full and stores %s; the goal is %s\n", pool, reading.Fill*100,
		describeStored(reading), describeGoal(goal))

	if goal.Stored > 0 && !reading.StoredRead {
		return errors.New("`ceph df` did not say how many bytes the cache pool stores, so a goal of bytes cannot be told")
	}

	if goal.Met(reading) {
		fmt.Fprintln(w, "the goal is met already, so nothing would be taken")

		return nil
	}

	plan, err := client.PressurePlan(ctx)
	if err != nil {
		return err
	}

	taken, held, fresh := 0, 0, 0
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  LAST USED\tGENERATION\tKEY")

	for _, p := range plan {
		switch {
		case p.Held:
			held++
		case p.Fresh:
			fresh++
		default:
			if taken < planShown {
				fmt.Fprintf(tw, "  %s\t%s\t%s\n", p.LastUsed.UTC().Format(time.RFC3339), p.Handle,
					strings.Join(p.Keys, ", "))
			}
			taken++
		}
	}
	_ = tw.Flush()

	if taken > planShown {
		fmt.Fprintf(w, "  (and %d more)\n", taken-planShown)
	}

	fmt.Fprintf(w, "would take an estimated %d generation(s), least recently used first, in steps, reading the "+
		"pool after each, until the goal is met; keeps %d a job holds and %d used within the hour. An estimate from "+
		"the index alone: eviction asks each image's own use and this host's mappings again, and how many it takes "+
		"depends on what each frees, which only the pool's reading says, since a generation frees what it does not "+
		"share with the one it was cloned from\n", taken, held, fresh)

	return nil
}

// printEviction says what an eviction did.
func printEviction(w io.Writer, pool string, goal ceph.EvictGoal, report ceph.EvictToReport) {
	fmt.Fprintf(w, "%s was %.1f%% full storing %s, and is %.1f%% full storing %s; %d generation(s) taken\n", pool,
		report.Before.Fill*100, describeStored(report.Before), report.After.Fill*100,
		describeStored(report.After), report.Evicted)

	if report.Met {
		fmt.Fprintf(w, "the goal, %s, is met\n", describeGoal(goal))

		return
	}

	fmt.Fprintf(w, "the goal, %s, is not met: %s\n", describeGoal(goal), report.Stopped)
}

// describeStored says how many bytes a reading says the pool stores, or that it said none.
func describeStored(reading ceph.PoolReading) string {
	if !reading.StoredRead {
		return "what `ceph df` did not say"
	}

	return humanize.Bytes(int64(min(reading.Stored, 1<<62)))
}

// describeGoal says a goal as an operator wrote it.
func describeGoal(goal ceph.EvictGoal) string {
	if goal.Stored > 0 {
		return humanize.Bytes(int64(min(goal.Stored, 1<<62))) + " stored"
	}

	return fmt.Sprintf("%.1f%% full", goal.Fill*100)
}
