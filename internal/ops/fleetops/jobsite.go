package fleetops

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/jobrecord"
)

// siteJobsLimit is the most jobs one site lists, each with a page of its own.
const siteJobsLimit = 500

// siteStepsBudget bounds the time a site spends asking GitHub for steps, across
// all its jobs; each read is bounded by stepsReadLimit too. The jobs built after
// it is spent say so. A variable only so a test can shorten it.
var siteStepsBudget = 5 * time.Minute

// siteLeaseID is a lease id a site may name a file after. billet mints 32 hex
// digits; the ledger asks only that an id is not blank, so any other id is
// refused rather than made into a path.
var siteLeaseID = regexp.MustCompile(`^[0-9A-Za-z_-]{1,128}$`)

// The views a site writes beside its index, each `billet jobs stats --html` for
// one grouping, in the order its navigation names them.
var siteViews = []struct{ by, file, label string }{
	{statsByWorkflow, "workflows.html", "Workflows"},
	{statsByNode, "nodes.html", "Nodes"},
	{statsByTier, "tiers.html", "Tiers"},
}

// cmdJobsSite writes a directory of static pages from the ledger: an index of
// the window's jobs, each job's page, and the statistics views, linked to one
// another, that open from disk and fetch nothing.
func cmdJobsSite(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet jobs site", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	since := defaultReportWindow
	addSinceFlag(fs, &since)
	out := fs.String("out", "", "the directory to write the site into (created; if it exists it must be empty)")
	repo := fs.String("repo", "", "list only this repository's jobs, as owner/name")
	var leases []string
	fs.Func("lease", "list exactly this job, which must have started in the window; repeat for more",
		func(s string) error {
			if !siteLeaseID.MatchString(s) {
				return fmt.Errorf("%q is not a lease id", s)
			}
			leases = append(leases, s)

			return nil
		})
	steps := fs.Bool("steps", false, "read each job's steps from GitHub for its page, about one request a job")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	leases = distinct(leases)
	switch {
	case *out == "":
		return errors.New("billet jobs site: --out names the directory to write the site into")
	case len(leases) > siteJobsLimit:
		return fmt.Errorf("billet jobs site: --lease names %d jobs, and a site lists at most %d", len(leases),
			siteJobsLimit)
	}
	// CLEANED AND MADE ABSOLUTE: a trailing slash would make the checks below
	// follow a symbolic link, and the directory the site is built in beside --out
	// is the parent of the absolute path.
	dest, err := filepath.Abs(*out)
	if err != nil {
		return fmt.Errorf("billet jobs site: --out %s: %w", *out, err)
	}
	// THE SAME FILE, NOT THE SAME SPELLING: a path through a symbolic link (as
	// /var is /private/var on macOS) names the working directory too.
	// COULD-NOT-TELL REFUSES: a working directory that cannot be read may still be
	// --out, and a rename would replace it.
	if err := notWorkingDirectory(dest); err != nil {
		return fmt.Errorf("billet jobs site: --out %s: %w", *out, err)
	}
	if *repo != "" {
		if _, _, ok := config.SplitRepository(*repo); !ok {
			return fmt.Errorf("billet jobs site: --repo takes owner/name, not %q", *repo)
		}
	}
	// REFUSED BEFORE ANYTHING IS READ, so a site that cannot land is not built
	// first; the rename at the end is what decides.
	if err := checkSiteOut(dest); err != nil {
		return err
	}

	a, closeDB, err := ControlPlaneAllocator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	var records jobRecordsOpener
	if *steps {
		records = memoRecords(configJobRecords(*cfgPath))
	}
	summary, err := writeJobSite(ctx, a, siteQuery{Repo: *repo, Leases: leases, Window: since, Now: time.Now(),
		Limit: siteJobsLimit}, records, dest)
	if err != nil {
		return err
	}

	for _, notice := range summary.notices {
		fmt.Fprintln(env.Stderr, "billet jobs site: "+notice)
	}
	if summary.stepsSkipped > 0 {
		fmt.Fprintf(env.Stderr, "billet jobs site: the %s budget for reading steps from GitHub was spent, and %d "+
			"job pages were written without their steps\n", siteStepsBudget, summary.stepsSkipped)
	}
	fmt.Fprintf(env.Stdout, "billet jobs site: %d job pages, the index and %d views written to %s\n",
		summary.pages, len(siteViews), *out)

	return nil
}

// notWorkingDirectory says dest is not the working directory, or why it may be:
// it is, or one of the two could not be read. A dest that does not exist is
// not.
func notWorkingDirectory(dest string) error {
	here, err := os.Stat(".")
	if err != nil {
		return fmt.Errorf("could not tell whether it is the working directory, which could not be read: %w", err)
	}
	there, err := os.Stat(dest)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("could not tell whether it is the working directory: %w", err)
	case os.SameFile(here, there):
		return errors.New("it is the working directory, which the site would replace; give a directory beside it")
	}

	return nil
}

// distinct is names without repeats, in the order first given.
func distinct(names []string) []string {
	seen := map[string]bool{}
	out := names[:0]
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}

	return out
}

// checkSiteOut refuses an --out that already holds something: a site is
// renamed into place whole, and one that replaced files would leave an earlier
// site's pages beside it. A symbolic link is not followed.
func checkSiteOut(out string) error {
	info, err := os.Lstat(out)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("billet jobs site: --out %s: %w", out, err)
	case !info.IsDir():
		return fmt.Errorf("billet jobs site: --out %s exists and is not a directory (a symbolic link is not "+
			"followed); give a new or empty directory", out)
	}
	dir, err := os.Open(out)
	if err != nil {
		return fmt.Errorf("billet jobs site: --out %s: %w", out, err)
	}
	names, err := dir.Readdirnames(1)
	if closeErr := dir.Close(); err == nil || errors.Is(err, io.EOF) {
		err = closeErr
	}
	switch {
	case err != nil:
		return fmt.Errorf("billet jobs site: --out %s: %w", out, err)
	case len(names) > 0:
		return fmt.Errorf("billet jobs site: --out %s is not empty; give a new or empty directory, or remove it",
			out)
	}

	return nil
}

// siteQuery is what one site is asked for.
type siteQuery struct {
	// Repo, when set, lists one repository's jobs and scopes the views to it.
	Repo string
	// Leases, when set, are exactly the jobs listed, each one of the window's.
	Leases []string
	Window time.Duration
	Now    time.Time
	// Limit is the most jobs listed when Leases names none.
	Limit int
}

// siteSelection is the jobs a site lists, and what it says about the rest.
type siteSelection struct {
	listed []alloc.JobFact
	// held is how many jobs of the window (and repository) were read; partial
	// says the read left the oldest out, so the window holds more.
	held    int
	partial bool
	// capped says the window held more jobs than the limit, and chosen that
	// --lease named the jobs listed.
	capped, chosen bool
}

// selectSiteJobs chooses the jobs a site lists from the window's, newest first.
//
// A LEASE NOT IN A PARTIAL READ IS COULD-NOT-TELL, never "outside the window":
// the read left the window's oldest jobs out, and it may be one of them.
func selectSiteJobs(current []alloc.JobFact, partial bool, q siteQuery) (siteSelection, error) {
	inRepo := factsOfRepo(current, q.Repo)
	sel := siteSelection{held: len(inRepo), partial: partial}
	from := q.Now.Add(-q.Window)

	if len(q.Leases) == 0 {
		sel.listed = inRepo[:min(len(inRepo), q.Limit)]
		sel.capped = len(inRepo) > q.Limit
	} else {
		sel.chosen = true
		started := make(map[string]*alloc.JobFact, len(current))
		for i := range current {
			started[current[i].LeaseID] = &current[i]
		}
		wanted := make(map[string]bool, len(q.Leases))
		for _, lease := range q.Leases {
			f, ok := started[lease]
			switch {
			case !ok && partial:
				return siteSelection{}, fmt.Errorf("billet jobs site: could not tell whether lease %s started from "+
					"%s to %s: the window holds more jobs than one read takes, and its oldest were not read; "+
					"shorten --since", lease, statsTime(from), statsTime(q.Now))
			case !ok:
				return siteSelection{}, fmt.Errorf("billet jobs site: lease %s did not start from %s to %s (a job "+
					"that never started has no row); widen --since to reach it", lease, statsTime(from),
					statsTime(q.Now))
			case q.Repo != "" && !strings.EqualFold(f.Repo, q.Repo):
				return siteSelection{}, fmt.Errorf("billet jobs site: lease %s ran in %s, not in --repo %s", lease,
					strconv.Quote(f.Repo), strconv.Quote(q.Repo))
			}
			wanted[lease] = true
		}
		for i := range inRepo {
			if wanted[inRepo[i].LeaseID] {
				sel.listed = append(sel.listed, inRepo[i])
			}
		}
	}

	for i := range sel.listed {
		if id := sel.listed[i].LeaseID; !siteLeaseID.MatchString(id) {
			return siteSelection{}, fmt.Errorf("billet jobs site: lease id %s cannot name a file, which a site "+
				"names each job's page after; list the others with --lease", strconv.Quote(id))
		}
	}

	return sel, nil
}

// siteSummary is what writing a site did, for the command to say.
type siteSummary struct {
	pages        int
	notices      []string
	stepsSkipped int
}

// writeJobSite reads the window once and writes the site into out.
//
// BUILT BESIDE out AND RENAMED INTO PLACE, so a site that failed, or was
// cancelled, leaves nothing; the rename is refused when out holds anything.
// The directory and every file are the owner's alone (0700, 0600): job names,
// repositories and workflows are the deployment's business, and sharing a site
// is a deliberate copy.
func writeJobSite(ctx context.Context, a *alloc.Allocator, q siteQuery, records jobRecordsOpener,
	out string,
) (siteSummary, error) {
	// ONE READ OF EACH WINDOW, which the index and every view are built from, so
	// no two pages of one site are of different snapshots.
	from := q.Now.Add(-q.Window)
	var (
		facts statsFacts
		err   error
	)
	if facts.current, facts.partial, err = a.JobFacts(ctx, from, q.Now); err != nil {
		return siteSummary{}, err
	}
	if facts.previous, facts.previousPartial, err = a.JobFacts(ctx, from.Add(-q.Window), from); err != nil {
		return siteSummary{}, err
	}
	sel, err := selectSiteJobs(facts.current, facts.partial, q)
	if err != nil {
		return siteSummary{}, err
	}

	tmp, err := os.MkdirTemp(filepath.Dir(filepath.Clean(out)), ".billet-site-*")
	if err != nil {
		return siteSummary{}, fmt.Errorf("billet jobs site: make a directory beside %s: %w", out, err)
	}
	summary, err := placeSite(ctx, a, q, facts, sel, records, tmp, out)
	if err != nil {
		// EVERY FAILURE REMOVES WHAT WAS BUILT, the rename's included, which
		// leaves tmp where it was.
		return siteSummary{}, errors.Join(err, os.RemoveAll(tmp))
	}

	return summary, nil
}

// placeSite writes the site's pages into tmp and renames it to out.
func placeSite(ctx context.Context, a *alloc.Allocator, q siteQuery, facts statsFacts, sel siteSelection,
	records jobRecordsOpener, tmp, out string,
) (siteSummary, error) {
	root, err := os.OpenRoot(tmp)
	if err != nil {
		return siteSummary{}, fmt.Errorf("billet jobs site: %w", err)
	}
	summary, err := writeSitePages(ctx, a, root, q, facts, sel, records)
	// CLOSED BEFORE THE RENAME, so a close that fails fails a site not yet in
	// place.
	if closeErr := root.Close(); err != nil || closeErr != nil {
		return siteSummary{}, errors.Join(err, closeErr)
	}
	// A SITE CANCELLED WHILE ITS LAST PAGES WERE WRITTEN IS NOT PUT IN PLACE: a
	// read that fails nothing (steps, egress, tests) swallows a cancellation.
	if err := ctx.Err(); err != nil {
		return siteSummary{}, fmt.Errorf("billet jobs site: %w", err)
	}
	if err := renameSite(tmp, out); err != nil {
		return siteSummary{}, err
	}

	return summary, nil
}

// renameSite puts the built site at out in one rename.
//
// THE SYSTEM CALL, NOT os.Rename, which refuses any directory already at the
// destination, an empty one included; rename(2) replaces an empty directory,
// and refuses one that holds anything (ENOTEMPTY or EEXIST) and anything that is
// not a directory (ENOTDIR), so out is never replaced when it holds something.
func renameSite(tmp, out string) error {
	// RETRIED ON EINTR, as os.Rename retries it: a network or FUSE mount can
	// answer a preempted call with it.
	for {
		err := syscall.Rename(tmp, out)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, syscall.EINTR):
			continue
		}

		return fmt.Errorf("billet jobs site: put the site at --out %s (it must not exist, or be an empty "+
			"directory): %w", out, &os.LinkError{Op: "rename", Old: tmp, New: out, Err: err})
	}
}

// writeSitePages writes every page of the site inside root: each job's, the
// index and the views.
func writeSitePages(ctx context.Context, a *alloc.Allocator, root *os.Root, q siteQuery, facts statsFacts,
	sel siteSelection, records jobRecordsOpener,
) (siteSummary, error) {
	if err := root.Mkdir("jobs", 0o700); err != nil {
		return siteSummary{}, fmt.Errorf("billet jobs site: %w", err)
	}
	skipped, err := writeSiteJobPages(ctx, a, root, sel.listed, records)
	if err != nil {
		return siteSummary{}, err
	}

	index, notices := siteIndexOf(q, sel)
	var page bytes.Buffer
	if err := renderSiteIndex(&page, index); err != nil {
		return siteSummary{}, err
	}
	if err := writeSiteFile(root, "index.html", page.Bytes()); err != nil {
		return siteSummary{}, err
	}

	for _, view := range siteViews {
		page.Reset()
		report := jobStatsOf(statsQuery{By: view.by, Repo: q.Repo, Window: q.Window, Now: q.Now}, facts)
		if err := renderJobStatsPageIn(&page, report, siteViewOf(view.file, view.by, sel)); err != nil {
			return siteSummary{}, err
		}
		if err := writeSiteFile(root, view.file, page.Bytes()); err != nil {
			return siteSummary{}, err
		}
	}

	return siteSummary{pages: len(sel.listed), notices: notices, stepsSkipped: skipped}, nil
}

// writeSiteJobPages writes each listed job's page, as `billet jobs show --html`
// renders it with a link back to the index, and says how many were written
// without their steps because the budget for reading them was spent.
//
// ONE PAGE AT A TIME: a page can be megabytes, and the site holds no two.
func writeSiteJobPages(ctx context.Context, a *alloc.Allocator, root *os.Root, listed []alloc.JobFact,
	records jobRecordsOpener,
) (int, error) {
	priors := jobPriors(ctx, a)
	deadline := time.Now().Add(siteStepsBudget)
	skipped := 0
	for i := range listed {
		if err := ctx.Err(); err != nil {
			return 0, fmt.Errorf("billet jobs site: %w", err)
		}
		lease := listed[i].LeaseID
		o := jobShow{asHTML: true, back: "../index.html", command: "billet jobs site"}
		switch {
		case records != nil && time.Now().Before(deadline):
			o.records = records
		case records != nil:
			skipped++
			o.noSteps = func(leaseID string) string {
				return "not read: this site's budget of " + siteStepsBudget.String() + " for reading steps from " +
					"GitHub was spent on the jobs before it; `billet jobs show " + leaseID + "` reads them"
			}
		default:
			o.noSteps = func(leaseID string) string {
				return "not read for a site, which would ask GitHub once for each job; `billet jobs site --steps` " +
					"or `billet jobs show " + leaseID + "` reads them"
			}
		}
		page, err := showJobOnce(ctx, a, priors, lease, o)
		if err != nil {
			return 0, fmt.Errorf("billet jobs site: the page of lease %s: %w", lease, err)
		}
		if err := writeSiteFile(root, "jobs/"+lease+".html", page); err != nil {
			return 0, err
		}
	}

	return skipped, nil
}

// writeSiteFile creates one file of the site, which must not exist yet, inside
// root, which no name can leave.
func writeSiteFile(root *os.Root, name string, body []byte) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("billet jobs site: create %s: %w", name, err)
	}
	if _, err := f.Write(body); err != nil {
		return errors.Join(fmt.Errorf("billet jobs site: write %s: %w", name, err), f.Close())
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("billet jobs site: write %s: %w", name, err)
	}

	return nil
}

// memoRecords opens one client per tier and repository and hands it to every
// job of them, so a site with steps reads the App key and mints its token once
// for each, not once for each job. A failed open is kept too, so a key that
// cannot be read is not read again for every job, unless the open failed
// because its own deadline passed.
func memoRecords(open jobRecordsOpener) jobRecordsOpener {
	type target struct{ tier, repo string }
	type opened struct {
		records github.JobRecords
		err     error
	}
	held := map[target]opened{}

	return func(ctx context.Context, tier, repo string) (github.JobRecords, error) {
		k := target{tier, repo}
		if o, ok := held[k]; ok {
			return o.records, o.err
		}
		records, err := open(ctx, tier, repo)
		if err == nil || ctx.Err() == nil {
			held[k] = opened{records, err}
		}

		return records, err
	}
}

// The site's index: its template, style sheet and script, embedded so the page
// is one file that fetches nothing.
var (
	//go:embed jobsite/index.html.tmpl
	siteIndexSource string
	//go:embed jobsite/index.css
	siteIndexStyle string
	//go:embed jobsite/index.js
	siteIndexScriptFile string

	siteIndexScript   = inlineScript(siteIndexScriptFile)
	siteIndexTemplate = template.Must(template.New("index").Parse(siteIndexSource))
)

// siteCovers says what the index's figures are, on the index itself.
const siteCovers = "Lists the jobs GitHub started on a runner of this deployment whose start falls in the window, " +
	"newest first. Duration runs from billet's record of the start to its record of GitHub's result, without " +
	"the lease's teardown, as the views take it; a job's page shows its runtime, which runs to the lease's " +
	"archive. Queue wait runs from GitHub's queue time (GitHub's clock) to billet's start. CPU is the user and " +
	"system time the host measured. Energy is what the host reported, with its source: package RAPL (a model), " +
	"a wall meter, or macOS's own estimate for the VM's process; a job on a bought shape that no host measured " +
	"is estimated from its charged vCPUs over its duration and says so, and an estimate is never a measurement. " +
	"Sorting by energy orders the figures as numbers across sources, which measure different things. A figure " +
	"with nothing behind it says why, and sorts last."

// siteCell is one figure of the index: its words, the number it sorts by (empty
// when there is none, which sorts last and is never read as zero), and how it
// was made, when that is not in the words.
type siteCell struct {
	Text, Sort, Title string
	Missing           bool
}

// siteRow is one job of the index. The keys are the exact values the views
// group by, so a view's link to a group selects exactly its jobs.
type siteRow struct {
	Href, Job                                 string
	Started                                   siteCell
	Repo, Workflow, WorkflowRef, Tier, Node   string
	RepoKey, WorkflowKey, TierKey, NodeKey    string
	Result, ResultKey, ResultClass            string
	Duration, Wait, CPU, Energy               siteCell
	MissingRepo, MissingWorkflow, MissingTier bool
	MissingNode                               bool
}

// siteIndexDocument is what the index's template renders, already worded.
type siteIndexDocument struct {
	Policy  string
	Style   template.CSS
	Script  template.JS
	Heading string
	Notices []string
	Covers  string
	Nav     []statsPageLink
	Count   string
	// Empty is what the index says when it lists no job.
	Empty string
	Rows  []siteRow
}

// siteIndexOf words the index, and returns the notices it carries, which the
// command also says.
func siteIndexOf(q siteQuery, sel siteSelection) (siteIndexDocument, []string) {
	from := q.Now.Add(-q.Window)
	doc := siteIndexDocument{
		Policy: inlineScriptPolicy(siteIndexScript), Style: template.CSS(siteIndexStyle),
		Script:  template.JS(siteIndexScript),
		Heading: fmt.Sprintf("Jobs that started from %s to %s", statsTime(from), statsTime(q.Now)),
		Covers:  siteCovers, Count: jobsCount(len(sel.listed)),
	}
	if q.Repo != "" {
		doc.Heading += " in " + strconv.Quote(q.Repo)
	}
	for _, view := range siteViews {
		doc.Nav = append(doc.Nav, statsPageLink{Href: view.file, Label: view.label})
	}

	// A PARTIAL READ IS NEVER WORDED AS THE WHOLE WINDOW: its oldest jobs were not
	// read, so a count is a lower bound and an absence could-not-tell.
	held, views := strconv.Itoa(sel.held), "the views count every job of the window"
	doc.Empty = "No job started in the window."
	if q.Repo != "" {
		doc.Empty = "No job of " + strconv.Quote(q.Repo) + " started in the window."
	}
	if sel.partial {
		doc.Notices = append(doc.Notices, "PARTIAL: the window holds more jobs than one read takes, and its "+
			"oldest were left out of the index and the views; shorten --since")
		// MORE THAN THE READ ONLY ACROSS EVERY REPOSITORY: the jobs left out may all
		// be another repository's, so one repository's count is a lower bound.
		held, views = "more than "+held, "the views count every job read"
		if q.Repo != "" {
			held = "at least " + strconv.Itoa(sel.held)
		}
		scope := ""
		if q.Repo != "" {
			scope = " in " + strconv.Quote(q.Repo)
		}
		doc.Empty = "No job of the window" + scope + " was read that this index lists: the window holds more " +
			"jobs than one read takes, and its oldest were left out; shorten --since."
	}
	switch {
	case sel.chosen:
		verb := "are"
		if len(sel.listed) == 1 {
			verb = "is"
		}
		doc.Notices = append(doc.Notices, fmt.Sprintf("Only the %s named with --lease %s listed, of %s "+
			"jobs the window holds; %s.", jobsCount(len(sel.listed)), verb, held, views))
	case sel.capped:
		doc.Notices = append(doc.Notices, fmt.Sprintf("The window holds %s jobs; the newest %d are listed, "+
			"and %s. Shorten --since, or choose jobs with --lease.", held, q.Limit, views))
	}

	for i := range sel.listed {
		doc.Rows = append(doc.Rows, siteRowOf(&sel.listed[i]))
	}

	return doc, doc.Notices
}

// jobsCount is a number of jobs in words.
func jobsCount(n int) string {
	if n == 1 {
		return "1 job"
	}

	return strconv.Itoa(n) + " jobs"
}

// siteRowOf words one job's row.
func siteRowOf(f *alloc.JobFact) siteRow {
	shown := func(s string) (string, bool) {
		if s == "" {
			return "not recorded", true
		}
		return s, false
	}
	row := siteRow{
		Href: "jobs/" + f.LeaseID + ".html", Job: f.JobName,
		Started: siteCell{Text: statsTime(f.StartedAt), Sort: strconv.FormatInt(f.StartedAt.Unix(), 10)},
		RepoKey: f.Repo, WorkflowKey: f.Workflow(), TierKey: f.Tier, NodeKey: f.Node, WorkflowRef: f.WorkflowRef,
	}
	if row.Job == "" {
		row.Job = "lease " + f.LeaseID
	}
	row.Repo, row.MissingRepo = shown(f.Repo)
	row.Workflow, row.MissingWorkflow = shown(f.Workflow())
	row.Tier, row.MissingTier = shown(f.Tier)
	row.Node, row.MissingNode = shown(f.Node)
	row.Result, row.ResultKey, row.ResultClass = siteOutcome(f)

	if d, ok := f.Duration(); ok {
		row.Duration = siteCell{Text: WaitText(d), Sort: strconv.FormatInt(d.Milliseconds(), 10)}
	} else {
		row.Duration = siteCell{Text: "not recorded", Missing: true}
	}
	if d, ok := f.Wait().Wait(); ok {
		row.Wait = siteCell{Text: WaitText(d), Sort: strconv.FormatInt(d.Milliseconds(), 10)}
	} else {
		row.Wait = siteCell{Text: "no GitHub queue time", Missing: true}
	}
	switch {
	case f.Usage == nil:
		row.CPU = siteCell{Text: "no report", Missing: true}
	case !f.Usage.Measured(alloc.UsageCPU):
		row.CPU = siteCell{Text: "not measured", Missing: true}
	default:
		cpu := f.Usage.CPUUserMicros + f.Usage.CPUSystemMicros
		row.CPU = siteCell{Text: seconds(cpu), Sort: strconv.FormatInt(cpu, 10)}
	}
	row.Energy = siteEnergy(f)

	return row
}

// siteOutcome is a job's result as the index shows it, the outcome word the
// views count it under, and the colour it is shown in. A word GitHub used that
// this binary does not know is shown as GitHub gave it.
func siteOutcome(f *alloc.JobFact) (string, string, string) {
	switch {
	case f.Succeeded():
		return f.Result, f.Result, "ok"
	case f.Attributed():
		result := f.Result
		if result == "" {
			result = "no result"
		}
		return result + " (billet's)", "billet's", "bad"
	case f.Result == statsResultFailed:
		return f.Result, f.Result, "bad"
	case f.Result == "":
		// MISSING, so it sorts last as every value with nothing behind it does.
		return "no result", "no result", "other missing"
	}

	return f.Result, f.Result, "other"
}

// siteEnergy is a job's energy as the index shows it: what the host measured,
// with its source, or the estimate worded as one, or that there is neither.
func siteEnergy(f *alloc.JobFact) siteCell {
	if u := f.Usage; u != nil && u.Measured(alloc.UsageEnergy) {
		cell := siteCell{Sort: strconv.FormatInt(u.EnergyActiveMicrojoules, 10)}
		figure := joules(u.EnergyActiveMicrojoules)
		switch u.EnergySource {
		case alloc.EnergyRAPL, alloc.EnergyMeter:
			cell.Text = figure + " active (" + u.EnergySource + ")"
		case alloc.EnergyProcess:
			// MACOS'S OWN ESTIMATE, as `billet jobs show` words it, never a meter's.
			cell.Text = figure + " (process: macOS's own estimate for the VM's process)"
		case alloc.EnergyRAPLUnsplit:
			cell.Text = figure + " (rapl-unsplit, idle inside)"
		case "":
			cell.Text = figure + " (source not recorded)"
		default:
			cell.Text = figure + " (" + strconv.Quote(u.EnergySource) + ")"
		}
		return cell
	}

	d, ran := f.Duration()
	if est, ok := jobrecord.EnergyEstimate(f.InstanceType, f.Usage, f.VCPU, d, ran); ok {
		return siteCell{Text: "estimated " + estimateJoules(est.Microjoules), Title: est.Method(),
			Sort: strconv.FormatInt(est.Microjoules, 10)}
	}

	return siteCell{Text: "not measured", Missing: true}
}

// renderSiteIndex writes the index as one HTML document. Every string in it is
// escaped by the template for where it lands; the style sheet and the script
// are the embedded ones, inserted as written so the script's hash holds.
func renderSiteIndex(w io.Writer, doc siteIndexDocument) error {
	if err := siteIndexTemplate.Execute(w, doc); err != nil {
		return fmt.Errorf("billet jobs site: write the index: %w", err)
	}

	return nil
}

// siteViewOf is what one view says as part of the site: its navigation, and
// each group's link to its jobs on the index, which the index's script selects
// by the fragment.
func siteViewOf(file, by string, sel siteSelection) *statsPageSite {
	nav := []statsPageLink{{Href: "index.html", Label: "All jobs"}}
	for _, view := range siteViews {
		if view.file != file {
			nav = append(nav, statsPageLink{Href: view.file, Label: view.label})
		}
	}

	listed := map[string]int{}
	for i := range sel.listed {
		listed[statsKey(by, &sel.listed[i])]++
	}
	why := fmt.Sprintf("the site lists the newest %d of the window's jobs", len(sel.listed))
	if sel.chosen {
		why = "the site lists only the jobs named with --lease"
	}

	// A PARTIAL READ COUNTS THE JOBS READ, never the window's, and an absence in
	// it is could-not-tell.
	const unread = " It may have more: the window holds more jobs than one read takes, and its oldest were " +
		"not read."
	return &statsPageSite{nav: nav, group: func(g *statsGroup) (string, string) {
		n, all := listed[g.Key], g.Current.Jobs
		href := siteIndexLink(by, g.Key)
		var text string
		switch {
		case all == 0 && sel.partial:
			return "", "None of its jobs in this window was read: the window holds more jobs than one read " +
				"takes, and its oldest were not read."
		case all == 0:
			return "", "None of its jobs started in this window."
		case n == 0:
			href, text = "", fmt.Sprintf("None of its %s in this window is listed: %s.", jobsCount(all), why)
		case n < all:
			text = fmt.Sprintf("List %d of its %s in this window (%s).", n, jobsCount(all), why)
		default:
			text = fmt.Sprintf("List its %s in this window.", jobsCount(all))
		}
		if sel.partial {
			text += unread
		}

		return href, text
	}}
}

// siteIndexLink is the index's address with a fragment naming one group, which
// the index's script reads as a filter. The key is the group's exact value,
// empty included, encoded as a query is.
func siteIndexLink(by, key string) string {
	return "index.html#" + url.Values{siteFacet(by): {key}}.Encode()
}

// siteFacet is the name the index's script knows a grouping's filter by.
func siteFacet(by string) string {
	if by == statsByRepository {
		return "repo"
	}

	return by
}
