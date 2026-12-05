package cache

import (
	"context"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
)

// keyGenerationsShown is how many keys the status names, most generations first.
const keyGenerationsShown = 10

// keyGenerationReader is what printKeyGenerations reads: the Ceph store, or a test's.
type keyGenerationReader interface {
	KeyGenerations(ctx context.Context) (ceph.GenerationReport, error)
	SupersededReasons(ctx context.Context, key string) ([]ceph.GenerationReason, error)
}

// openKeyGenerations opens the site's store for a node with a ceph block.
var openKeyGenerations = func(cfg *config.CephConfig) (keyGenerationReader, error) {
	client, err := ceph.New(*cfg)
	if err != nil {
		// NOT the typed nil: a nil *Client in the interface would pass a nil check.
		return nil, err
	}

	return client, nil
}

// reportKeyGenerations prints each key's generations on a node whose site stores
// its caches in Ceph (#799). A read it cannot make is said and fails nothing: the
// rest of the status does not depend on it. It runs rbd as the invoking account,
// which on a node the host role converged is root's keyring.
//
// why names a key whose superseded generations are each explained (#1523), from rbd as
// well as the index; empty explains none, since that costs a few commands a generation.
func reportKeyGenerations(ctx context.Context, w io.Writer, cfg *config.Config, now time.Time, why string) {
	if cfg.Node == nil || cfg.Node.Ceph == nil {
		if why != "" {
			fmt.Fprintln(w, "\n--why needs this node's ceph block, which names the cache pool")
		}

		return
	}

	client, err := openKeyGenerations(cfg.Node.Ceph)
	if err != nil {
		fmt.Fprintf(w, "\ncache generations UNCHECKED: %v\n", err)

		return
	}

	report, err := client.KeyGenerations(ctx)
	if err != nil {
		fmt.Fprintf(w, "\ncache generations UNCHECKED: %v\n", err)

		return
	}

	printKeyGenerations(w, report, cfg.Node.Ceph.CachePool, now)

	if why == "" {
		return
	}

	reasons, err := client.SupersededReasons(ctx, why)
	if err != nil {
		fmt.Fprintf(w, "\nwhy %s's superseded generations are kept: UNCHECKED: %v\n", why, err)

		return
	}

	printSupersededReasons(w, why, reasons)
}

// printSupersededReasons names each superseded generation of key and what keeps it.
func printSupersededReasons(w io.Writer, key string, reasons []ceph.GenerationReason) {
	fmt.Fprintf(w, "\nsuperseded generations of %s: %d\n", key, len(reasons))

	if len(reasons) == 0 {
		return
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  GENERATION\tKEPT BECAUSE\tBY")

	for _, r := range reasons {
		by := r.Detail
		if by == "" {
			by = "-"
		}

		fmt.Fprintf(tw, "  %s\t%s\t%s\n", r.Handle, r.Reason, by)
	}

	_ = tw.Flush()

	fmt.Fprintln(w, "  A generation read by a clone waits for that clone: a retired writer in the trash goes "+
		"once the generation published from it goes, so a key's lineage unwinds from its newest end.")
}

// printKeyGenerations names the keys holding the most generations in the pool.
func printKeyGenerations(w io.Writer, report ceph.GenerationReport, pool string, now time.Time) {
	keys := report.Keys

	// DISTINCT HERE, BY KEY BELOW: a generation two keys share counts once in the
	// total and once in each key's row, so the rows can add up to more.
	fmt.Fprintf(w, "\ncache generations in %s: %d distinct across %d key(s); one that keys share is "+
		"in each key's row\n", pool, report.Generations, len(keys))

	if report.Unreadable > 0 {
		fmt.Fprintf(w, "  %d index record(s) could not be read, so these counts may be low\n", report.Unreadable)
	}

	// AN ABANDONED CANDIDATE KEEPS ITS LINEAGE (#1523), so it is said beside the keys.
	if report.Unrecorded > 0 {
		fmt.Fprintf(w, "  %d candidate(s) no record names: publications in flight, or abandoned ones, each of "+
			"which keeps the superseded generations of its lineage until eviction takes it, an hour after it "+
			"was made once no session of its node names it\n", report.Unrecorded)
	}

	if len(keys) == 0 {
		return
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  GENERATIONS\tSUPERSEDED\tFRESH\tHELD\tLAST USED\tKEY")

	for i, k := range keys {
		if i == keyGenerationsShown {
			break
		}

		used := "never"
		if !k.LastUsed.IsZero() {
			used = now.Sub(k.LastUsed).Round(time.Minute).String() + " ago"
		}

		fmt.Fprintf(tw, "  %d\t%d\t%d\t%d\t%s\t%s\n", k.Generations, k.Superseded, k.Fresh, k.Held, used, k.Key)
	}

	_ = tw.Flush()

	if len(keys) > keyGenerationsShown {
		fmt.Fprintf(w, "  (and %d more key(s))\n", len(keys)-keyGenerationsShown)
	}

	fmt.Fprintln(w, "  FRESH: superseded and used within the hour eviction waits, by the index's records (eviction "+
		"reads each image's own use, which --why shows). HELD: named by a job's active "+
		"record. The rest wait for a later generation of their lineage, or the next sweep: "+
		"`billet cache status --why KEY` says which.")
}
