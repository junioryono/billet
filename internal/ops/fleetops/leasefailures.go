package fleetops

import (
	"context"
	"fmt"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
)

// cmdLeasesFailures shows jobs that did not succeed while billet's own
// infrastructure was disrupted.
//
// ATTRIBUTION, AND WHAT BECAME OF IT. Re-running is a side effect on somebody's
// repository, and a deploy or a migration must not happen twice because a machine
// went away, so billet re-runs only for a tier that asks and only on the proof
// ADR-029 holds, and says here what it decided. GitHub does not requeue a job whose
// runner vanished mid-execution, so for every other row what this view gives is any
// way at all for the person whose build went red to tell a broken host from a
// broken test.
//
// It reports two facts and joins them nowhere else: GitHub's own conclusion for
// the job, and what billet observed happening to that lease. The footer says
// out loud that the pairing is circumstantial, because a view that reads as a
// verdict is worse than no view.
func cmdLeasesFailures(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet leases failures", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	since := fs.Duration("since", 24*time.Hour, "how far back to look")
	limit := fs.Int("limit", 50, "most rows to print")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *since <= 0 {
		return fmt.Errorf("--since must be positive, got %s", *since)
	}

	if *limit <= 0 {
		return fmt.Errorf("--limit must be positive, got %d", *limit)
	}

	a, closeDB, err := ControlPlaneAllocator(ctx, *cfgPath)
	if err != nil {
		return err
	}

	defer closeDB()

	failures, err := a.AttributedFailures(ctx, time.Now().Add(-*since), *limit)
	if err != nil {
		return err
	}

	if len(failures) == 0 {
		fmt.Fprintf(env.Stdout, "No job in the last %s failed while billet's infrastructure was disrupted.\n",
			cli.ShortDuration(*since))

		return nil
	}

	printAttributedFailures(env, failures)

	fmt.Fprintf(env.Stdout, "\nThese jobs did not succeed, and billet's own infrastructure was disrupted while\n")
	fmt.Fprintf(env.Stdout, "their leases could still have been running them. That is CIRCUMSTANTIAL: billet\n")
	fmt.Fprintf(env.Stdout, "cannot tell a broken host from a broken build, and a job on this list may have\n")
	fmt.Fprintf(env.Stdout, "failed on its own merits.\n\n")
	fmt.Fprintf(env.Stdout, "GitHub does not requeue a job whose runner vanished mid-execution. billet re-runs\n")
	fmt.Fprintf(env.Stdout, "one only for a tier with retry.disrupted, and only when GitHub's own record of the\n")
	fmt.Fprintf(env.Stdout, "job shows its runner was lost, because re-running is a side effect on your\n")
	fmt.Fprintf(env.Stdout, "repository and a deploy or a migration must not happen twice because a machine\n")
	fmt.Fprintf(env.Stdout, "went away. RE-RUN says what was decided; a dash is nothing decided. Otherwise\n")
	fmt.Fprintf(env.Stdout, "re-run failed jobs from the workflow run page if the disruption explains the failure.\n")

	return nil
}

func printAttributedFailures(env cli.Env, failures []alloc.AttributedFailure) {
	w := tabwriter.NewWriter(env.Stdout, 0, 0, 3, ' ', 0)
	// THE LEASE LEADS, as in every other `billet leases` view, so a row here can be
	// carried straight to `billet leases held` — a job whose teardown is still
	// wedged on the host that vanished appears in both.
	//
	// NO REQUEST COLUMN, deliberately. A lease's request id is billet's SCHEDULER
	// identity, and for a pooled runner it is a negative synthetic one issued
	// before GitHub chose the job — so printing it beside the workflow run that
	// actually executed pairs two different identities under headings that read as
	// one, and shows an operator "-3" where they expect a GitHub id. The run is
	// what finds the build; the lease is what finds it here.
	//
	// THE VARIABLE-LENGTH FIELD IS LAST, because the reclaim detail is a sentence a
	// node wrote and every column after it would be pushed around by its width.
	fmt.Fprintln(w, "LEASE\tTIER\tNODE\tRUN\tGITHUB SAID\tDISRUPTED\tRE-RUN\tBILLET SAW")

	for i := range failures {
		f := &failures[i]
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			f.LeaseID, f.Tier, orUnknown(f.Node),
			identifier(f.RunID),
			// QUOTED. GitHub's result is a free-form string from an upstream
			// billet does not control, and the reclaim detail beside it is text a
			// NODE supplied — both are printed into a report an operator reads as
			// billet's own output, where an unquoted newline forges a row.
			strconv.Quote(f.Result), ago(f.DisruptedAt), rerunColumn(f.RerunDecision),
			explainDisruption(f.Disruption, f.Detail))
	}

	_ = w.Flush()
}

// rerunColumn renders a re-run decision, or a dash for none. Quoted where this
// binary does not know the word, which a newer binary may have written.
func rerunColumn(d alloc.RerunDecision) string {
	switch d {
	case "":
		return "-"
	case alloc.RerunRequested, alloc.RerunUnconfirmed, alloc.RerunUnproven, alloc.RerunMixed, alloc.RerunLimit,
		alloc.RerunSuperseded, alloc.RerunExpired, alloc.RerunFailed:
		return string(d)
	default:
		return strconv.Quote(string(d))
	}
}

// explainDisruption renders one disruption in an operator's language.
//
// TOTAL OVER ANYTHING IT DOES NOT KNOW. The vocabulary is closed in Go rather
// than in the schema, so a row written by a newer binary — or by hand — reaches
// this. Printing the raw token quoted is honest; dropping the row would hide the
// very thing it was recorded for.
func explainDisruption(d alloc.Disruption, detail string) string {
	switch d {
	case alloc.DisruptionNodeForgotten:
		return "its host stopped answering this control plane"
	case alloc.DisruptionGuestAbsent:
		return "its host reported an inventory without this guest"
	case alloc.DisruptionReclaimed:
		if detail != "" {
			return "the machine was reclaimed: " + strconv.Quote(detail)
		}

		return "the machine was reclaimed"
	case alloc.DisruptionHeldPastLimit:
		return "billet destroyed it under the node's configured custody limit"
	case alloc.DisruptionRootPoolFull:
		return "its node stopped it because the pool its root disk was on ran out of space"
	case alloc.DisruptionEgressUnrestored:
		return "its node stopped it because its network rules could not be restored"
	}

	return strconv.Quote(string(d))
}

// identifier renders the workflow run, or a dash when none was ever recorded — a
// bare 0 reads as an id. A row without one still names the lease, the host and
// the time, which is what an operator has to go on when GitHub's completion
// carried no run.
func identifier(id int64) string {
	if id == 0 {
		return "-"
	}

	return strconv.FormatInt(id, 10)
}

func orUnknown(s string) string {
	if s == "" {
		return "-"
	}

	return s
}

// ago renders how long ago a recorded timestamp was.
//
// The raw stamp is printed unchanged when it cannot be parsed, rather than
// silently becoming "0s ago" — a report that invents a time is worse than one
// that shows an operator the bytes it could not read.
func ago(stamp string) string {
	t, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return stamp
	}

	d := time.Since(t)
	if d < time.Minute {
		return "<1m ago"
	}

	return d.Round(time.Minute).String() + " ago"
}
