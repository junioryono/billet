package fleetops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/state"
)

// siteJob is a job of a fixed ledger that started ago before reportNow and
// succeeded a minute later, on one node, tier and workflow.
func siteJob(lease string, ago time.Duration) fixedJob {
	return fixedJob{lease: lease, tier: "billet-2vcpu", node: "epyc-1", repo: "acme/api", workflow: fixedWorkflow,
		job: "test", run: 1, result: "succeeded", startedAgo: ago, ran: time.Minute, vcpu: 2}
}

// siteOver writes a site over a fixed ledger of jobs, by default the week to
// reportNow, and returns its files by their path inside it.
func siteOver(t *testing.T, q siteQuery, jobs []fixedJob) (map[string]string, siteSummary) {
	t.Helper()

	if q.Window == 0 {
		q.Window = 7 * 24 * time.Hour
	}
	if q.Now.IsZero() {
		q.Now = reportNow
	}
	if q.Limit == 0 {
		q.Limit = siteJobsLimit
	}
	out := filepath.Join(t.TempDir(), "site")
	summary, err := writeJobSite(t.Context(), fixedAllocator(t, jobs), q, nil, out)
	if err != nil {
		t.Fatalf("writeJobSite: %v", err)
	}

	return readSite(t, out), summary
}

// readSite is every file of a site, by its slash-separated path inside it.
func readSite(t *testing.T, dir string) map[string]string {
	t.Helper()

	files := map[string]string{}
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = string(body)

		return nil
	}); err != nil {
		t.Fatalf("read the site: %v", err)
	}

	return files
}

var siteJobLink = regexp.MustCompile(`<a href="jobs/([^"]+)\.html">`)

// indexedLeases is the leases the index links to, in its order.
func indexedLeases(index string) []string {
	var out []string
	for _, m := range siteJobLink.FindAllStringSubmatch(index, -1) {
		out = append(out, m[1])
	}

	return out
}

// jobPages is the leases the site holds a page for, sorted.
func jobPages(files map[string]string) []string {
	var out []string
	for name := range files {
		if lease, ok := strings.CutPrefix(name, "jobs/"); ok {
			out = append(out, strings.TrimSuffix(lease, ".html"))
		}
	}
	slices.Sort(out)

	return out
}

// siteRowFor is the index's row of one lease.
func siteRowFor(t *testing.T, index, lease string) string {
	t.Helper()

	at := strings.Index(index, `href="jobs/`+lease+`.html"`)
	if at < 0 {
		t.Fatalf("the index has no row for %s", lease)
	}
	start := strings.LastIndex(index[:at], "<tr ")
	end := strings.Index(index[at:], "</tr>")

	return index[start : at+end]
}

// THE INDEX LISTS EXACTLY THE WINDOW'S JOBS, newest first, and the site holds a
// page for each of them and no other: a job of the window before is in the views'
// comparison and not on the index, and --repo, compared without regard to case,
// keeps one repository's.
func TestTheSiteListsExactlyTheWindowsJobs(t *testing.T) {
	t.Parallel()

	other := siteJob("other", 3*time.Hour)
	other.repo = "acme/web"
	jobs := []fixedJob{siteJob("older", 48*time.Hour), siteJob("newer", time.Hour), other,
		siteJob("before", 8*24*time.Hour)}

	files, summary := siteOver(t, siteQuery{}, jobs)
	if got, want := indexedLeases(files["index.html"]), []string{"newer", "other", "older"}; !slices.Equal(got, want) {
		t.Errorf("the index lists %v, want the window's jobs newest first, %v", got, want)
	}
	if got, want := jobPages(files), []string{"newer", "older", "other"}; !slices.Equal(got, want) {
		t.Errorf("the site holds pages for %v, want %v", got, want)
	}
	if summary.pages != 3 || len(summary.notices) != 0 {
		t.Errorf("summary = %+v, want 3 pages and nothing to say", summary)
	}
	for _, view := range siteViews {
		if _, ok := files[view.file]; !ok {
			t.Errorf("the site has no %s", view.file)
		}
	}
	if len(files) != 3+1+len(siteViews) {
		t.Errorf("the site holds %d files, want its pages, index and views: %v", len(files), slices.Sorted(maps.Keys(files)))
	}

	files, _ = siteOver(t, siteQuery{Repo: "ACME/API"}, jobs)
	if got, want := indexedLeases(files["index.html"]), []string{"newer", "older"}; !slices.Equal(got, want) {
		t.Errorf("with --repo the index lists %v, want %v", got, want)
	}
	if got, want := jobPages(files), []string{"newer", "older"}; !slices.Equal(got, want) {
		t.Errorf("with --repo the site holds pages for %v, want %v", got, want)
	}
	if !strings.Contains(files["index.html"], `in &#34;ACME/API&#34;</h1>`) {
		t.Errorf("the index does not name its repository:\n%s", files["index.html"])
	}
	// THE VIEWS ARE SCOPED TO THE REPOSITORY TOO: the node's jobs of acme/web are
	// not among its jobs here.
	if want := "List its 2 jobs in this window."; !strings.Contains(files["nodes.html"], want) {
		t.Errorf("with --repo the node view does not say %q:\n%s", want, files["nodes.html"])
	}
}

var siteHref = regexp.MustCompile(`href="([^"]*)"`)

// hrefs is every link of a page, unescaped.
func hrefs(page string) []string {
	var out []string
	for _, m := range siteHref.FindAllStringSubmatch(page, -1) {
		out = append(out, html.UnescapeString(m[1]))
	}

	return out
}

// EVERY LINK ON THE SITE RESOLVES INSIDE IT: relative, with no scheme, host or
// absolute path, to a file the site holds, or a fragment of the page itself. The
// index leads to every job and every view, every job page back to the index, and
// every view's group of listed jobs to the index.
func TestEveryLinkOnTheSiteResolvesInsideIt(t *testing.T) {
	t.Parallel()

	nameless := siteJob("nameless", 5*time.Hour)
	nameless.node, nameless.job = "", ""
	files, _ := siteOver(t, siteQuery{}, []fixedJob{siteJob("a1", time.Hour), siteJob("a2", 2*time.Hour), nameless,
		siteJob("before", 8*24*time.Hour)})

	targets := map[string]map[string]bool{}
	for name, page := range files {
		links := hrefs(page)
		if len(links) == 0 {
			t.Errorf("%s links nowhere", name)
		}
		targets[name] = map[string]bool{}
		for _, link := range links {
			if strings.HasPrefix(link, "#") {
				continue
			}
			u, err := url.Parse(link)
			if err != nil {
				t.Errorf("%s links to %q, which is not a URL: %v", name, link, err)
				continue
			}
			if u.Scheme != "" || u.Host != "" || u.Opaque != "" || strings.HasPrefix(u.Path, "/") {
				t.Errorf("%s links to %q, which leaves the site", name, link)
				continue
			}
			target := path.Clean(path.Join(path.Dir(name), u.Path))
			if _, ok := files[target]; !ok {
				t.Errorf("%s links to %q, which resolves to %s, a file the site does not hold", name, link, target)
			}
			targets[name][target] = true
		}
	}

	for name := range files {
		switch {
		case strings.HasPrefix(name, "jobs/"):
			if !targets["index.html"][name] {
				t.Errorf("the index does not lead to %s", name)
			}
			if !targets[name]["index.html"] {
				t.Errorf("%s does not lead back to the index", name)
			}
		case name != "index.html":
			if !targets["index.html"][name] {
				t.Errorf("the index does not lead to %s", name)
			}
			if !strings.Contains(files[name], `<a href="index.html#`) {
				t.Errorf("%s does not lead from a group to its jobs on the index", name)
			}
		}
	}
	for _, page := range files {
		assertSitePage(t, page, true)
	}
	if !strings.Contains(files["index.html"], `<a href="jobs/nameless.html">lease nameless</a>`) {
		t.Errorf("a job with no name is not listed by its lease")
	}
}

// assertSitePage checks a page of a site: its policy forbids every fetch and
// every script but its own, which runs only by its hash, and, unless the page
// shows hostile text, nothing in it names something to load.
func assertSitePage(t *testing.T, page string, checkFetches bool) {
	t.Helper()

	m := policyMeta.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("the page has no Content-Security-Policy meta tag")
	}
	directives := map[string]string{}
	for d := range strings.SplitSeq(html.UnescapeString(m[1]), ";") {
		name, value, _ := strings.Cut(strings.TrimSpace(d), " ")
		directives[name] = value
	}
	if directives["default-src"] != "'none'" || directives["style-src"] != "'unsafe-inline'" ||
		directives["base-uri"] != "'none'" || directives["form-action"] != "'none'" {
		t.Errorf("policy = %q", m[1])
	}

	switch n := strings.Count(page, "<script"); n {
	case 0:
		if _, ok := directives["script-src"]; ok {
			t.Errorf("a page with no script admits one: %q", m[1])
		}
	case 1:
		open, end := strings.Index(page, "<script>"), strings.Index(page, "</script>")
		if open < 0 || end < open {
			t.Fatalf("no <script>...</script> in the page")
		}
		sum := sha256.Sum256([]byte(page[open+len("<script>") : end]))
		if want := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"; directives["script-src"] != want {
			t.Errorf("script-src = %s, want the inline script's hash %s", directives["script-src"], want)
		}
	default:
		t.Errorf("the page has %d script elements, want one at most", n)
	}

	if !checkFetches {
		return
	}
	lower := strings.ToLower(page)
	for _, fetch := range []string{"src=", "url(", "@import", "<link", "<img", "<iframe", "<object", "<embed",
		"<base", "srcset", "http:", "https:", "fetch(", "xmlhttprequest", "<form", "innerhtml"} {
		if strings.Contains(lower, fetch) {
			t.Errorf("the page contains %q, which can load something", fetch)
		}
	}
	for _, link := range hrefs(page) {
		if strings.Contains(link, "//") {
			t.Errorf("the page links to %q", link)
		}
	}
}

// A HOSTILE NAME IS TEXT ON EVERY PAGE: a workflow, a job, a repository, a node
// and a tier holding markup land escaped on the index, on the job's page and in
// every view, the index and the job's page each still run their one script by
// its hash, and the views run none.
func TestASiteEscapesAHostileNameOnEveryPage(t *testing.T) {
	t.Parallel()

	job := siteJob("hostile", time.Hour)
	job.workflow, job.job, job.repo, job.node, job.tier = hostile+"@refs/heads/main", hostile, hostile, hostile, hostile
	files, _ := siteOver(t, siteQuery{}, []fixedJob{job})

	escaped := `&lt;script&gt;alert(`
	for name, page := range files {
		if !strings.Contains(page, escaped) {
			t.Errorf("%s does not show the hostile name as text", name)
		}
		for _, raw := range []string{"<script>alert", "<img", "<b>", "it's"} {
			if strings.Contains(page, raw) {
				t.Errorf("%s carries %q unescaped", name, raw)
			}
		}
		assertSitePage(t, page, false)
	}
	for name, want := range map[string]int{"index.html": 1, "jobs/hostile.html": 1, "workflows.html": 0,
		"nodes.html": 0, "tiers.html": 0} {
		if _, ok := files[name]; !ok {
			t.Errorf("the site has no %s", name)
			continue
		}
		if n := strings.Count(files[name], "<script"); n != want {
			t.Errorf("%s holds %d script elements, want %d", name, n, want)
		}
	}

	// THE NAME IN A LINK is the exact key, which the index's script matches the
	// row's attribute against.
	link := ""
	for _, l := range hrefs(files["workflows.html"]) {
		if strings.HasPrefix(l, "index.html#") {
			link = l
		}
	}
	values, err := url.ParseQuery(strings.TrimPrefix(link, "index.html#"))
	if err != nil || values.Get("workflow") != hostile {
		t.Errorf("the workflow view links to %q (%v), want the index filtered to the hostile workflow", link, err)
	}
	if want := `data-workflow="` + html.EscapeString(hostile) + `"`; !strings.Contains(files["index.html"], want) {
		t.Errorf("the index's row does not carry the workflow's exact key %s:\n%s", want, files["index.html"])
	}
}

// A SITE IS CAPPED AND SAYS SO: past the limit the newest jobs are listed, the
// index says how many the window holds, and each view says how many of a group's
// jobs the site lists, which the command also says on stderr.
func TestTheSiteIsCappedAndSaysSo(t *testing.T) {
	t.Parallel()

	files, summary := siteOver(t, siteQuery{Limit: 2}, []fixedJob{siteJob("c", 3*time.Hour), siteJob("a", time.Hour),
		siteJob("b", 2*time.Hour)})
	if got, want := indexedLeases(files["index.html"]), []string{"a", "b"}; !slices.Equal(got, want) {
		t.Errorf("the index lists %v, want the newest two, %v", got, want)
	}
	if got, want := jobPages(files), []string{"a", "b"}; !slices.Equal(got, want) {
		t.Errorf("the site holds pages for %v, want %v", got, want)
	}
	notice := "The window holds 3 jobs; the newest 2 are listed, and the views count every job of the window."
	if len(summary.notices) != 1 || !strings.HasPrefix(summary.notices[0], notice) {
		t.Errorf("notices = %q, want one saying %q", summary.notices, notice)
	}
	if !strings.Contains(files["index.html"], notice) {
		t.Errorf("the index does not say %q", notice)
	}
	if want := "List 2 of its 3 jobs in this window (the site lists the newest 2 of the window&#39;s jobs)."; !strings.Contains(files["nodes.html"], want) {
		t.Errorf("the node view does not say %q:\n%s", want, files["nodes.html"])
	}
	if siteJobsLimit != 500 {
		t.Errorf("siteJobsLimit = %d, want the 500 the reference documents", siteJobsLimit)
	}
}

// --lease LISTS EXACTLY THE JOBS IT NAMES, each of which must have started in
// the window, while the views count every job of the window; a lease it cannot
// list is refused by name, and one a partial read may have left out is
// could-not-tell.
func TestLeasePicksExactlyTheJobsNamed(t *testing.T) {
	t.Parallel()

	web := siteJob("web", 4*time.Hour)
	web.repo, web.node = "acme/web", "web-1"
	jobs := []fixedJob{siteJob("a", time.Hour), siteJob("b", 2*time.Hour), siteJob("c", 3*time.Hour), web,
		siteJob("before", 8*24*time.Hour)}

	files, summary := siteOver(t, siteQuery{Leases: []string{"c", "a"}}, jobs)
	if got, want := indexedLeases(files["index.html"]), []string{"a", "c"}; !slices.Equal(got, want) {
		t.Errorf("the index lists %v, want the named jobs newest first, %v", got, want)
	}
	if got, want := jobPages(files), []string{"a", "c"}; !slices.Equal(got, want) {
		t.Errorf("the site holds pages for %v, want %v", got, want)
	}
	notice := "Only the 2 jobs named with --lease are listed, of 4 jobs the window holds"
	if len(summary.notices) != 1 || !strings.HasPrefix(summary.notices[0], notice) {
		t.Errorf("notices = %q, want one saying %q", summary.notices, notice)
	}
	nodes := files["nodes.html"]
	for _, want := range []string{
		"List 2 of its 3 jobs in this window (the site lists only the jobs named with --lease).",
		"None of its 1 job in this window is listed: the site lists only the jobs named with --lease.",
	} {
		if !strings.Contains(nodes, want) {
			t.Errorf("the node view does not say %q:\n%s", want, nodes)
		}
	}
	if slices.Contains(hrefs(nodes), "index.html#node=web-1") {
		t.Errorf("a group with none of its jobs listed links to the index")
	}

	a := fixedAllocator(t, jobs)
	from := reportNow.Add(-7 * 24 * time.Hour)
	current, partial, err := a.JobFacts(t.Context(), from, reportNow)
	if err != nil || partial {
		t.Fatalf("JobFacts = %v, partial %v", err, partial)
	}
	q := siteQuery{Window: 7 * 24 * time.Hour, Now: reportNow, Limit: siteJobsLimit}
	for _, tc := range []struct {
		leases  []string
		repo    string
		partial bool
		want    string
	}{
		{[]string{"a", "before"}, "", false, "lease before did not start from 2026-10-09T08:00:00Z to " +
			"2026-10-16T08:00:00Z (a job that never started has no row); widen --since"},
		{[]string{"nowhere"}, "", false, "lease nowhere did not start from"},
		{[]string{"web"}, "acme/api", false, `lease web ran in "acme/web", not in --repo "acme/api"`},
		{[]string{"nowhere"}, "", true, "could not tell whether lease nowhere started from"},
	} {
		q.Leases, q.Repo = tc.leases, tc.repo
		_, err := selectSiteJobs(current, tc.partial, q)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("selectSiteJobs(%v, repo %q, partial %v) = %v, want it refused saying %q", tc.leases, tc.repo,
				tc.partial, err, tc.want)
		}
	}

	q.Leases, q.Repo = []string{"a"}, ""
	if sel, err := selectSiteJobs(current, true, q); err != nil || len(sel.listed) != 1 {
		t.Errorf("a lease a partial read holds is refused: %v", err)
	}
	q.Leases, q.Repo = []string{"a"}, "ACME/API"
	if sel, err := selectSiteJobs(current, false, q); err != nil || len(sel.listed) != 1 {
		t.Errorf("a lease of --repo in another case is refused: %v", err)
	}
}

// A PARTIAL READ IS NEVER WORDED AS THE WHOLE WINDOW: the index says the read
// left jobs out, a count is of the jobs read, and a group with none read is
// could-not-tell rather than none.
func TestAPartialReadIsNeverWordedAsTheWholeWindow(t *testing.T) {
	t.Parallel()

	q := siteQuery{Window: 7 * 24 * time.Hour, Now: reportNow, Limit: 1}
	listed := []alloc.JobFact{{LeaseID: "a", Node: "epyc-1", StartedAt: reportNow.Add(-time.Hour)}}
	doc, notices := siteIndexOf(q, siteSelection{listed: listed, held: 3, partial: true, capped: true})
	for _, want := range []string{"PARTIAL: the window holds more jobs than one read takes",
		"The window holds more than 3 jobs; the newest 1 are listed, and the views count every job read."} {
		if !slices.ContainsFunc(notices, func(n string) bool { return strings.HasPrefix(n, want) }) {
			t.Errorf("notices = %q, want one saying %q", notices, want)
		}
	}
	if !slices.Equal(doc.Notices, notices) {
		t.Errorf("the index carries %q, and the command says %q", doc.Notices, notices)
	}
	empty, _ := siteIndexOf(q, siteSelection{partial: true})
	if !strings.HasPrefix(empty.Empty, "No job of the window was read that this index lists") {
		t.Errorf("an empty index of a partial read says %q", empty.Empty)
	}
	// ONE REPOSITORY'S COUNT IN A PARTIAL READ IS A LOWER BOUND: the jobs left
	// out may all be another's.
	q.Repo = "acme/api"
	_, scoped := siteIndexOf(q, siteSelection{listed: listed, held: 3, partial: true, capped: true})
	if !slices.ContainsFunc(scoped, func(n string) bool { return strings.HasPrefix(n, "The window holds at least 3 jobs;") }) {
		t.Errorf("notices = %q, want the repository's count as a lower bound", scoped)
	}
	q.Repo = ""

	var page bytes.Buffer
	if err := renderJobStatsPageIn(&page, jobStats{By: statsByNode, Partial: true},
		siteViewOf("nodes.html", statsByNode, siteSelection{partial: true})); err != nil {
		t.Fatalf("renderJobStatsPageIn: %v", err)
	}
	if !strings.Contains(page.String(), "No job was read in either window that this report counts") {
		t.Errorf("an empty view of a partial read does not say it could not tell:\n%s", page.String())
	}
	// A COMPLETE READ KEEPS THE WORDS `billet jobs stats` HAS ALWAYS PRINTED, on
	// its page and in its text.
	page.Reset()
	if err := renderJobStatsPage(&page, jobStats{By: statsByNode}); err != nil {
		t.Fatalf("renderJobStatsPage: %v", err)
	}
	if !strings.Contains(page.String(), `<p class="why">No job started in either window.</p>`) {
		t.Errorf("an empty complete view changed its words:\n%s", page.String())
	}
	var text bytes.Buffer
	renderJobStats(&text, jobStats{By: statsByNode})
	if !strings.Contains(text.String(), "\nno job started in either window\n") {
		t.Errorf("an empty complete report changed its words:\n%s", text.String())
	}

	site := siteViewOf("nodes.html", statsByNode, siteSelection{listed: listed, partial: true})
	if href, text := site.group(&statsGroup{Key: "gone-1"}); href != "" ||
		!strings.HasPrefix(text, "None of its jobs in this window was read") {
		t.Errorf("a group with no job read says %q and links to %q", text, href)
	}
	if href, text := site.group(&statsGroup{Key: "epyc-1", Current: statsFigures{Jobs: 1}}); href == "" ||
		!strings.Contains(text, "It may have more") {
		t.Errorf("a group of a partial read says %q, which does not say it may have more", text)
	}
}

// A LEASE ID THAT CANNOT NAME A FILE IS REFUSED, never made into a path.
func TestASiteRefusesALeaseIDThatCannotNameAFile(t *testing.T) {
	t.Parallel()

	a := fixedAllocator(t, []fixedJob{siteJob("..", time.Hour), siteJob("fine", 2*time.Hour)})
	out := filepath.Join(t.TempDir(), "site")
	_, err := writeJobSite(t.Context(), a, siteQuery{Window: 7 * 24 * time.Hour, Now: reportNow,
		Limit: siteJobsLimit}, nil, out)
	if err == nil || !strings.Contains(err.Error(), `lease id ".." cannot name a file`) {
		t.Errorf("writeJobSite = %v, want the lease id refused", err)
	}
	if _, statErr := os.Lstat(out); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("a refused site left %s: %v", out, statErr)
	}
}

// A FIGURE WITH NOTHING BEHIND IT IS SHOWN MISSING, sorts last, and is never a
// zero; an estimate is worded as one and never as a measurement.
func TestAMissingFigureIsShownMissing(t *testing.T) {
	t.Parallel()

	bare := siteJob("bare", time.Hour)
	bare.ran, bare.result = 0, ""
	nocpu := siteJob("nocpu", 2*time.Hour)
	nocpu.usage = &fixedUsage{unmeasured: alloc.UsageCPU + "," + alloc.UsageEnergy}
	bought := siteJob("bought", 3*time.Hour)
	bought.instanceType, bought.ran = "c7i.large", 10*time.Minute
	measured := siteJob("measured", 4*time.Hour)
	measured.queued = 30 * time.Second
	measured.usage = &fixedUsage{cpuUser: 3_000_000, cpuSystem: 1_000_000, activeUJ: 5_000_000,
		energySource: alloc.EnergyRAPL}
	disrupted := siteJob("disrupted", 5*time.Hour)
	disrupted.result, disrupted.disruption = "failed", "host_lost"
	process := siteJob("process", 6*time.Hour)
	process.usage = &fixedUsage{activeUJ: 2_000_000, energySource: alloc.EnergyProcess}
	unsplit := siteJob("unsplit", 7*time.Hour)
	unsplit.usage = &fixedUsage{activeUJ: 3_000_000, energySource: alloc.EnergyRAPLUnsplit}
	files, _ := siteOver(t, siteQuery{}, []fixedJob{bare, nocpu, bought, measured, disrupted, process, unsplit})
	index := files["index.html"]

	for lease, wants := range map[string][]string{
		"bare": {
			`<td class="other missing">no result</td>`,
			`<td data-sort="" class="missing">not recorded</td>`,
			`<td data-sort="" class="missing">no GitHub queue time</td>`,
			`<td data-sort="" class="missing">no report</td>`,
			`<td data-sort="" class="missing">not measured</td>`,
		},
		"nocpu": {
			`<td data-sort="" class="missing">not measured</td><td data-sort="" class="missing">not measured</td>`,
		},
		"bought": {`class="estimate" title="`, `>estimated `},
		"measured": {
			`<td data-sort="30000">30s</td>`,
			`<td data-sort="4000000">4.0s</td>`,
			`<td data-sort="5000000">5.0 J active (rapl)</td>`,
		},
		// TWO FACTS, AS THE VIEWS COUNT THEM: GitHub's word and billet's part.
		"disrupted": {`data-result="billet&#39;s"`, `<td class="bad">failed (billet&#39;s)</td>`},
		"process":   {`>2.0 J (process: macOS&#39;s own estimate for the VM&#39;s process)</td>`},
		"unsplit":   {`>3.0 J (rapl-unsplit, idle inside)</td>`},
	} {
		row := siteRowFor(t, index, lease)
		for _, want := range wants {
			if !strings.Contains(row, want) {
				t.Errorf("the row of %s does not hold %q:\n%s", lease, want, row)
			}
		}
		if slices.Contains([]string{"bare", "nocpu", "bought"}, lease) && strings.Contains(row, `data-sort="0"`) {
			t.Errorf("the row of %s sorts a missing figure as zero:\n%s", lease, row)
		}
	}
	if row := siteRowFor(t, index, "bought"); strings.Contains(row, "active") {
		t.Errorf("an estimate is worded as a measurement:\n%s", row)
	}
}

// EACH VIEW LEADS FROM A GROUP TO ITS JOBS ON THE INDEX by the group's exact key,
// an empty one included, and says how many it lists; a group with no job in the
// window links nowhere. The page `billet jobs stats --html` prints links nowhere.
func TestTheViewsLinkEachGroupToItsJobs(t *testing.T) {
	t.Parallel()

	nameless := siteJob("nameless", 3*time.Hour)
	nameless.node = ""
	retired := siteJob("retired", 8*24*time.Hour)
	retired.node = "gone-1"
	jobs := []fixedJob{siteJob("a", time.Hour), siteJob("b", 2*time.Hour), nameless, retired}
	files, _ := siteOver(t, siteQuery{}, jobs)
	nodes := files["nodes.html"]

	links := hrefs(nodes)
	for _, want := range []string{"index.html#node=epyc-1", "index.html#node="} {
		if !slices.Contains(links, want) {
			t.Errorf("the node view does not link to %q: %v", want, links)
		}
	}
	for _, want := range []string{"List its 2 jobs in this window.", "List its 1 job in this window.",
		"None of its jobs started in this window."} {
		if !strings.Contains(nodes, want) {
			t.Errorf("the node view does not say %q:\n%s", want, nodes)
		}
	}
	if !strings.Contains(nodes, "gone-1") || slices.ContainsFunc(links, func(l string) bool {
		return strings.Contains(l, "gone-1")
	}) {
		t.Errorf("the group of the window before is missing, or links to the index: %v", links)
	}
	if !slices.Contains(links, "index.html") || !slices.Contains(links, "workflows.html") ||
		!slices.Contains(links, "tiers.html") || slices.Contains(links, "nodes.html") {
		t.Errorf("the node view's navigation is %v, want the index and the other two views", links)
	}
	if row := siteRowFor(t, files["index.html"], "a"); !strings.Contains(row, `data-node="epyc-1"`) {
		t.Errorf("a row does not carry its node's exact key:\n%s", row)
	}
	if row := siteRowFor(t, files["index.html"], "nameless"); !strings.Contains(row, `data-node=""`) {
		t.Errorf("a row with no node does not carry the empty key:\n%s", row)
	}
	if row := siteRowFor(t, files["index.html"], "a"); !strings.Contains(row, `data-tier="billet-2vcpu"`) ||
		!strings.Contains(row, `data-workflow="acme/api/.github/workflows/ci.yml"`) {
		t.Errorf("a row does not carry its tier's and its workflow's exact keys:\n%s", row)
	}
	if want := "List its 3 jobs in this window."; !strings.Contains(files["tiers.html"], want) {
		t.Errorf("the tier view does not say %q:\n%s", want, files["tiers.html"])
	}

	var page bytes.Buffer
	if err := renderJobStatsPage(&page, statsOver(t, statsByNode, "", jobs)); err != nil {
		t.Fatalf("renderJobStatsPage: %v", err)
	}
	if strings.Contains(page.String(), "href") || strings.Contains(page.String(), "<nav") {
		t.Errorf("the page billet jobs stats --html prints links somewhere:\n%s", page.String())
	}
}

// siteEnv is an env whose output a test reads.
func siteEnv() (cli.Env, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer

	return cli.Env{Stdout: &stdout, Stderr: &stderr, Stdin: strings.NewReader(""),
		Getenv: func(string) string { return "" }}, &stdout, &stderr
}

// THROUGH THE COMMAND: a flag that would change the question or the place is
// refused by name; a site lands whole in a new or empty --out, the owner's
// alone; and a site that fails part way leaves nothing behind.
//
// Not parallel: it sets the package's afterJobShown.
func TestJobsSiteThroughTheCommand(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	seedLedger(t, stateDir)
	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	drift := time.Since(reportNow)
	web := siteJob("web", 3*time.Hour-drift)
	web.repo = "acme/web"
	writeFixedJobs(t, db, []fixedJob{siteJob("recent", time.Hour-drift), siteJob("earlier", 2*time.Hour-drift),
		web, siteJob("old", 48*time.Hour-drift)})
	if err := db.Close(); err != nil {
		t.Fatalf("close the ledger: %v", err)
	}

	dir := t.TempDir()
	full := filepath.Join(dir, "full")
	if err := os.Mkdir(full, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(full, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	many := []string{}
	for i := range siteJobsLimit + 1 {
		many = append(many, "--lease", fmt.Sprintf("%032x", i))
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "--out names the directory to write the site into"},
		{[]string{"--out", full}, "is not empty; give a new or empty directory"},
		{[]string{"--out", file}, "exists and is not a directory"},
		{[]string{"--out", filepath.Join(dir, "x"), "--repo", "api"}, `--repo takes owner/name, not "api"`},
		{[]string{"--out", filepath.Join(dir, "x"), "--since", "0d"}, `"0d" is not between 1d and`},
		{[]string{"--out", filepath.Join(dir, "x"), "--lease", "../x"}, `"../x" is not a lease id`},
		{append([]string{"--out", filepath.Join(dir, "x")}, many...), "--lease names 501 jobs, and a site lists at most 500"},
	} {
		env, _, _ := siteEnv()
		err := Jobs(t.Context(), env, append([]string{"site", "--config", cfg}, tc.args...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("billet jobs site %v = %v, want it refused saying %q", tc.args, err, tc.want)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "x")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused site left its --out: %v", err)
	}

	empty := filepath.Join(dir, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	// --since leaves out the job of two days ago, and --repo the job of acme/web.
	for _, out := range []string{filepath.Join(dir, "new"), empty} {
		env, stdout, _ := siteEnv()
		if err := Jobs(t.Context(), env, []string{"site", "--config", cfg, "--since", "1d", "--repo", "acme/api",
			"--out", out}); err != nil {
			t.Fatalf("billet jobs site --out %s: %v", out, err)
		}
		if want := "billet jobs site: 2 job pages, the index and 3 views written to " + out; !strings.Contains(stdout.String(), want) {
			t.Errorf("stdout = %q, want %q", stdout.String(), want)
		}
		files := readSite(t, out)
		if got, want := jobPages(files), []string{"earlier", "recent"}; !slices.Equal(got, want) {
			t.Errorf("the site holds pages for %v, want %v", got, want)
		}
		if !strings.Contains(files["jobs/recent.html"], "not read for a site, which would ask GitHub once for each job") {
			t.Errorf("a page without --steps does not say why it has no steps")
		}
		for name, want := range map[string]fs.FileMode{out: 0o700, filepath.Join(out, "jobs"): 0o700,
			filepath.Join(out, "index.html"): 0o600, filepath.Join(out, "jobs", "recent.html"): 0o600} {
			info, err := os.Stat(name)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			if info.Mode().Perm() != want {
				t.Errorf("%s has mode %v, want %v", name, info.Mode().Perm(), want)
			}
		}
	}

	// --lease LISTS THE JOB IT NAMES, and the command says so on stderr.
	chosen := filepath.Join(dir, "chosen")
	env, _, stderr := siteEnv()
	if err := Jobs(t.Context(), env, []string{"site", "--config", cfg, "--since", "1d", "--lease", "recent",
		"--out", chosen}); err != nil {
		t.Fatalf("billet jobs site --lease recent: %v", err)
	}
	if got, want := jobPages(readSite(t, chosen)), []string{"recent"}; !slices.Equal(got, want) {
		t.Errorf("with --lease the site holds pages for %v, want %v", got, want)
	}
	if want := "billet jobs site: Only the 1 job named with --lease is listed, of 3 jobs the window holds"; !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr = %q, want it to say %q", stderr.String(), want)
	}

	// A SYMBOLIC LINK AT --out IS NOT FOLLOWED, even to an empty directory.
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	// A TRAILING SLASH, which would have a lookup follow the link, is cleaned off.
	for _, out := range []string{link, link + "/"} {
		env, _, _ = siteEnv()
		if err := Jobs(t.Context(), env, []string{"site", "--config", cfg, "--out", out}); err == nil ||
			!strings.Contains(err.Error(), "exists and is not a directory") {
			t.Errorf("a symbolic link at --out %s = %v, want it refused", out, err)
		}
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Errorf("the link's target holds %v (%v), want it untouched", entries, err)
	}

	// A SITE CANCELLED PART WAY: the first page's retirement re-read fails on the
	// cancelled context, and neither --out nor the directory it was built in is
	// left.
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	afterJobShown = func(*alloc.Allocator) { cancel() }
	t.Cleanup(func() { afterJobShown = nil })
	failed := filepath.Join(dir, "failed")
	env, _, _ = siteEnv()
	err = Jobs(ctx, env, []string{"site", "--config", cfg, "--since", "1d", "--out", failed})
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "the page of lease") {
		t.Fatalf("a site cancelled while its first page was built = %v, want the cancellation", err)
	}
	if _, err := os.Lstat(failed); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a failed site left its --out: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".billet-site-") {
			t.Errorf("a failed site left %s", e.Name())
		}
	}

	// THE WORKING DIRECTORY IS NEVER --out, however it is spelled: the site
	// would replace the directory a shell stands in.
	here := filepath.Join(dir, "here")
	if err := os.Mkdir(here, 0o700); err != nil {
		t.Fatal(err)
	}
	// THROUGH A LINKED PARENT, a spelling no comparison of strings would catch:
	// its last part is the real, empty directory, so only the file comparison
	// refuses it.
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	t.Chdir(here)
	for _, out := range []string{".", here, here + "/", filepath.Join(alias, "here")} {
		env, _, _ = siteEnv()
		if err := Jobs(t.Context(), env, []string{"site", "--config", cfg, "--out", out}); err == nil ||
			!strings.Contains(err.Error(), "is the working directory") {
			t.Errorf("billet jobs site --out %s from inside it = %v, want it refused", out, err)
		}
	}
}

// A JOB'S PAGE CLAIMS GITHUB'S RECORD ONLY WHEN IT READ IT: `billet jobs show
// --html` of a job no GitHub job is recorded for names the ledger alone.
func TestAJobPageClaimsGitHubsRecordOnlyWhenItWasRead(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	lease := seedPageJob(t, stateDir, alloc.HistoryJob{}, nil, nil, nil)

	page := showHTML(t, cfg, lease)
	if !strings.Contains(page, "<footer>Rendered by <code>billet jobs show --html</code> from the ledger. ") {
		t.Errorf("the page of a job whose steps were not read claims more than the ledger:\n%s", page)
	}
	if strings.Contains(page, "GitHub's record of the run") {
		t.Errorf("the page claims GitHub's record, which it did not read")
	}
}

// A SITE CANCELLED AFTER ITS LAST PAGE IS NOT PUT IN PLACE: a job whose detail
// is already retired has no marker to read again, so nothing on the way to the
// rename fails on the cancellation but the check made before it.
//
// Not parallel: it sets the package's afterJobShown.
func TestASiteCancelledAfterItsLastPageIsNotPutInPlace(t *testing.T) {
	stateDir := t.TempDir()
	seedLedger(t, stateDir)
	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	writeFixedJobs(t, db, []fixedJob{siteJob("retired", time.Hour)})
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET detail_retired_at = ? WHERE lease_id = ?`,
			fixedStamp(reportNow), "retired")
		return err
	}); err != nil {
		t.Fatalf("retire the job's detail: %v", err)
	}
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{waitTier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	shown := 0
	afterJobShown = func(*alloc.Allocator) {
		shown++
		cancel()
	}
	t.Cleanup(func() { afterJobShown = nil })
	dir := t.TempDir()
	out := filepath.Join(dir, "site")
	_, err = writeJobSite(ctx, a, siteQuery{Window: 7 * 24 * time.Hour, Now: reportNow, Limit: siteJobsLimit}, nil,
		out)
	if shown != 1 {
		t.Fatalf("the job's page was built %d times, want once", shown)
	}
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "the page of lease") {
		t.Fatalf("writeJobSite = %v, want the cancellation found after the last page", err)
	}
	if _, err := os.Lstat(out); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a cancelled site was put at --out: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("a cancelled site left %v beside --out", entries)
	}
}

// siteGitHub stands in for GitHub's job list with jobs, counting the job lists
// asked for and the installation tokens minted.
func siteGitHub(t *testing.T, jobs string) (*atomic.Int32, *atomic.Int32) {
	t.Helper()

	var asked, minted atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/2/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		minted.Add(1)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"installation-secret","expires_at":%q}`,
			time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	})
	mux.HandleFunc("GET /repos/acme/api/actions/runs/4242/jobs", func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		fmt.Fprint(w, jobs)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	prev := app.GitHubAPIBase
	app.GitHubAPIBase = srv.URL
	t.Cleanup(func() { app.GitHubAPIBase = prev })

	return &asked, &minted
}

// copyJob writes a second record of a job as another lease's, started later by
// shift, so two jobs name the same GitHub run.
func copyJob(t *testing.T, stateDir, lease, copied string, shift time.Duration) {
	t.Helper()

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Fatalf("close the ledger: %v", err)
		}
	}()
	started := fixedStamp(pageSecond(shift.Seconds()))
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, stmt := range []string{
			`CREATE TEMP TABLE copied AS SELECT * FROM job_history WHERE lease_id = ?`,
			// A NEW ROW HAS NO USAGE NUMBER YET, which the ledger holds unique.
			`UPDATE copied SET lease_id = ?, started_at = ?, usage_seq = 0, usage_mark = ''`,
			`INSERT INTO job_history SELECT * FROM copied`,
			`DROP TABLE copied`,
		} {
			var args []any
			switch {
			case strings.HasPrefix(stmt, "CREATE"):
				args = []any{lease}
			case strings.HasPrefix(stmt, "UPDATE"):
				args = []any{copied, started}
			}
			if _, err := tx.ExecContext(t.Context(), stmt, args...); err != nil {
				return fmt.Errorf("%s: %w", stmt, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("copy the job: %v", err)
	}
}

// WITH --steps EACH PAGE HOLDS ITS STEPS, and the client they are read with is
// opened once for a tier and repository: two jobs of one repository mint one
// installation token. Without it GitHub is asked nothing; and once the steps
// budget is spent, the pages after it say so and GitHub is asked nothing more.
//
// Not parallel: it points the package's GitHub base at a stand-in, and shortens
// siteStepsBudget.
func TestStepsAreReadOnceAClientWithSteps(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	points := exampleSeries()
	measured := exampleUsage(points)
	lease := seedPageJob(t, stateDir, exampleJob, &measured, clockedSeriesOf(t, points), nil)
	const second = "0123456789abcdef0123456789abcdef"
	copyJob(t, stateDir, lease, second, 30*time.Minute)
	asked, minted := siteGitHub(t, fmt.Sprintf(`{"total_count":2,"jobs":[
		{"id":7001,"name":"build","run_attempt":1,"runner_name":"billet-%s","steps":[%s]},
		{"id":7002,"name":"build","run_attempt":1,"runner_name":"billet-%s","steps":[%s]}]}`,
		lease, pageStepsJSON, second, pageStepsJSON))

	q := siteQuery{Window: 7 * 24 * time.Hour, Now: pageSecond(3600), Limit: siteJobsLimit}
	// EACH WRITE OPENS THE LEDGER AND CLOSES IT, as the command does, so no two
	// operator handles are open at once.
	write := func(records jobRecordsOpener) (map[string]string, siteSummary) {
		t.Helper()
		a, closeDB, err := ControlPlaneAllocator(t.Context(), cfg)
		if err != nil {
			t.Fatalf("open the ledger: %v", err)
		}
		defer closeDB()
		out := filepath.Join(t.TempDir(), "site")
		summary, err := writeJobSite(t.Context(), a, q, records, out)
		if err != nil {
			t.Fatalf("writeJobSite: %v", err)
		}
		return readSite(t, out), summary
	}

	// THROUGH THE COMMAND, so the client it builds for --steps is the one counted.
	command := func(args ...string) (map[string]string, string) {
		t.Helper()
		out := filepath.Join(t.TempDir(), "site")
		env, _, stderr := siteEnv()
		if err := Jobs(t.Context(), env, append([]string{"site", "--config", cfg, "--since", "36500d", "--out", out},
			args...)); err != nil {
			t.Fatalf("billet jobs site %v: %v", args, err)
		}
		return readSite(t, out), stderr.String()
	}

	files, stderr := command("--steps")
	if asked.Load() != 2 || minted.Load() != 1 || strings.Contains(stderr, "budget") {
		t.Errorf("GitHub was asked for %d job lists and minted %d tokens (stderr %q), want 2 lists on 1 token",
			asked.Load(), minted.Load(), stderr)
	}
	for _, l := range []string{lease, second} {
		page := files["jobs/"+l+".html"]
		if !strings.Contains(page, `<span class="name">Build</span>`) {
			t.Errorf("the page of %s does not hold its steps", l)
		}
		if !strings.Contains(page, "from the ledger and GitHub&#39;s record of the run") &&
			!strings.Contains(page, "from the ledger and GitHub's record of the run") {
			t.Errorf("the page of %s does not say it read GitHub's record", l)
		}
	}

	asked.Store(0)
	minted.Store(0)
	files, _ = write(nil)
	if asked.Load() != 0 || minted.Load() != 0 {
		t.Errorf("a site without --steps asked GitHub %d times and minted %d tokens", asked.Load(), minted.Load())
	}
	if page := files["jobs/"+lease+".html"]; !strings.Contains(page, "not read for a site") ||
		strings.Contains(page, "GitHub's record of the run.") {
		t.Errorf("a page without steps does not say why, or claims GitHub's record")
	}

	prev := siteStepsBudget
	siteStepsBudget = 0
	t.Cleanup(func() { siteStepsBudget = prev })
	files, summary := write(memoRecords(configJobRecords(cfg)))
	if asked.Load() != 0 || summary.stepsSkipped != 2 {
		t.Errorf("past the budget GitHub was asked %d times and %d pages were skipped, want 0 and 2", asked.Load(),
			summary.stepsSkipped)
	}
	if _, spent := command("--steps"); !strings.Contains(spent,
		"billet jobs site: the 0s budget for reading steps from GitHub was spent, and 2 job pages were written "+
			"without their steps") {
		t.Errorf("stderr = %q, want it to say the budget was spent", spent)
	}
	if !strings.Contains(files["jobs/"+second+".html"], "this site&#39;s budget of 0s for reading steps from GitHub was spent") {
		t.Errorf("a page past the budget does not say it was spent")
	}
}

// memoRecords keeps what it opened, a failure included, but not a failure of an
// open whose own deadline passed.
func TestMemoRecordsOpensOnceATarget(t *testing.T) {
	t.Parallel()

	opens := 0
	broken := errors.New("no key")
	open := memoRecords(func(ctx context.Context, tier, repo string) (github.JobRecords, error) {
		opens++
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, broken
	})
	for range 3 {
		if _, err := open(t.Context(), "t", "acme/api"); !errors.Is(err, broken) {
			t.Fatalf("open = %v, want the opener's error", err)
		}
	}
	if _, err := open(t.Context(), "t", "acme/web"); !errors.Is(err, broken) {
		t.Fatalf("open = %v", err)
	}
	// THE TIER IS PART OF THE TARGET: the App a job is read with is its tier's.
	if _, err := open(t.Context(), "t2", "acme/api"); !errors.Is(err, broken) {
		t.Fatalf("open = %v", err)
	}
	if opens != 3 {
		t.Errorf("opened %d times for three targets, want 3", opens)
	}

	done, cancel := context.WithCancel(t.Context())
	cancel()
	for range 2 {
		if _, err := open(done, "t", "acme/other"); !errors.Is(err, context.Canceled) {
			t.Fatalf("open = %v, want the cancellation", err)
		}
	}
	if opens != 5 {
		t.Errorf("a failure past its own deadline was kept: %d opens, want 5", opens)
	}
}

// exampleSiteDir is the committed example site, published with the docs.
var exampleSiteDir = filepath.Join("..", "..", "..", "docs", "_static", "examples", "jobs-site")

// THE SITE IS THE LEDGER'S RECORD OF ITS JOBS, read as the command reads it, and
// it is the committed example the docs publish (BILLET_UPDATE_FIXTURES=1
// rewrites it), so a change to any of its pages is a change a reviewer sees.
// The example job of `billet jobs show --html`, with its steps, beside a failed
// job on a bought shape and a cancelled one.
//
// Not parallel: it points the package's GitHub base at a stand-in.
func TestJobsSiteIsTheCommittedExample(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	points := exampleSeries()
	measured := exampleUsage(points)
	lease := seedPageJob(t, stateDir, exampleJob, &measured, clockedSeriesOf(t, points), exampleGuest(t))
	fakeJobsGitHub(t, stepsOn(lease, pageStepsJSON))

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	failed := fixedJob{lease: "3b9e41c07d2a4f68a1c5e0d9b7f2a614", tier: "billet-2vcpu", node: "", repo: "acme/api",
		workflow: "acme/api/.github/workflows/release.yml@refs/heads/main", job: "publish (linux, arm64)", run: 4301,
		attempt: 1, result: "failed", startedAgo: 30 * time.Hour, ran: 7 * time.Minute, queued: 42 * time.Second,
		vcpu: 4, memory: 16 << 30, priceMicros: 170_000, instanceType: "c7g.xlarge"}
	canceled := fixedJob{lease: "c41d8e2a9f0b4e37b6a2d5c1e8f3a079", tier: "billet-2vcpu", node: "epyc-1",
		repo: "acme/web", workflow: "acme/web/.github/workflows/ci.yml@refs/heads/main", job: "lint", run: 4310,
		attempt: 1, result: "canceled", startedAgo: 2 * time.Hour, ran: 40 * time.Second, queued: 3 * time.Second,
		vcpu: 2, memory: 8 << 30, usage: &fixedUsage{windowMS: 40_000, cpuUser: 21_000_000, cpuSystem: 4_000_000,
			memoryPeak: 900 << 20, activeUJ: 410_000_000, idleUJ: 120_000_000, energySource: alloc.EnergyRAPL}}
	writeFixedJobs(t, db, []fixedJob{failed, canceled})
	if err := db.Close(); err != nil {
		t.Fatalf("close the ledger: %v", err)
	}

	a, closeDB, err := ControlPlaneAllocator(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	defer closeDB()
	out := filepath.Join(t.TempDir(), "site")
	if _, err := writeJobSite(t.Context(), a, siteQuery{Window: 7 * 24 * time.Hour, Now: reportNow,
		Limit: siteJobsLimit}, memoRecords(configJobRecords(cfg)), out); err != nil {
		t.Fatalf("writeJobSite: %v", err)
	}
	site := map[string]string{}
	for name, body := range readSite(t, out) {
		site[strings.ReplaceAll(name, lease, exampleLease)] = strings.ReplaceAll(body, lease, exampleLease)
	}

	if os.Getenv("BILLET_UPDATE_FIXTURES") == "1" {
		if err := os.RemoveAll(exampleSiteDir); err != nil {
			t.Fatal(err)
		}
		for name, body := range site {
			p := filepath.Join(exampleSiteDir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := os.Stat(exampleSiteDir); err != nil {
		t.Fatalf("%v (run with BILLET_UPDATE_FIXTURES=1 to write the example)", err)
	}
	committed := readSite(t, exampleSiteDir)
	if got, want := slices.Sorted(maps.Keys(committed)), slices.Sorted(maps.Keys(site)); !slices.Equal(got, want) {
		t.Fatalf("%s holds %v, and the site is %v; run with BILLET_UPDATE_FIXTURES=1", exampleSiteDir, got, want)
	}
	for name, body := range site {
		if committed[name] != body {
			t.Errorf("%s differs from what billet jobs site writes; run with BILLET_UPDATE_FIXTURES=1", name)
		}
	}

	// WHAT THE EXAMPLE IS FOR, said outright so a regenerated example that lost it
	// fails here rather than in review.
	index := site["index.html"]
	if got := indexedLeases(index); len(got) != 3 || got[0] != canceled.lease || got[1] != failed.lease ||
		got[2] != exampleLease {
		t.Errorf("the example's index lists %v, want its three jobs newest first", got)
	}
	for _, want := range []string{`<a href="jobs/` + exampleLease + `.html">build (ubuntu, go 1.26)</a>`,
		`class="estimate" title="`, `<td class="bad">failed</td>`, `<td class="other">canceled</td>`} {
		if !strings.Contains(index, want) {
			t.Errorf("the example's index does not hold %q", want)
		}
	}
	if !strings.Contains(site["jobs/"+exampleLease+".html"], `<span class="name">Build</span>`) {
		t.Errorf("the example job's page does not hold its steps")
	}
}
